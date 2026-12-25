package llmwire

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// The Responses protocol: POST /responses, for a profile with wire_api:
// responses. Same intents, same plan, same bounds, same pricing as Chat
// Completions; only the body, the reply and the stream are spelled
// differently. Every wire fact below was MEASURED on gpt-6.1-sol through
// LiteLLM 1.105.1 → Azure Switzerland North (`gpt-6.1-sol-2026-09-29`,
// upstream `/openai/v1/responses?api-version=preview`), 2026-10-19, unless it
// says otherwise. gpt-6.2-sol on api.openai.com directly, 2026-11-20
// (eval_responses_test.go), agreed on every point it reached: the stateless
// replay accepted, each tool_choice honoured, a native stream (first data
// 0.58s of 1.51s, usage on response.completed).
//
// STATELESS, ALWAYS
//
//   - store:false and include:["reasoning.encrypted_content"] on every call.
//     The model's reasoning comes back as an encrypted item and goes back in
//     on the next round, so no turn depends on the server remembering one.
//     previous_response_id is never sent.
//   - Round two of a tool loop replaying the reasoning item, the
//     function_call and its function_call_output was accepted, input_tokens
//     97 → 177, and it returned a NEW reasoning item: a turn's items
//     accumulate, and every one goes back each round (Message.ResponseItems).
//   - Replayed trimmed to what the API takes as input: a reasoning item as
//     {type,id,summary,encrypted_content} (no `content`), a call as
//     {type,id,call_id,name,arguments} (no `status`, `namespace`). That is the
//     exact shape round two sent.
//   - A readable summary of the reasoning comes only when asked for
//     (ChatRequest.ShowReasoning → reasoning.summary "auto"). NOT measured
//     on OpenAI. grok-4.7 sends one unasked (MEASURED 2026-12-25).
//     Its parts are separate blocks of text with nothing between them on the
//     wire, so they are joined with a blank line, streamed and assembled
//     alike. The item replays with its summary as it came.
//
// TOOLS
//
//   - Function tools come back `"strict": true` although none was sent: the
//     protocol defaults them strict, which rejects any schema that is not
//     closed. So `strict` is always sent, false unless the caller set it.
//   - tool_choice auto, required, none and the forced {"type":"function",
//     "name":…} were each honoured; two tools in one turn gave two
//     function_call items.
//
// STREAMING
//
//   - Dispatched on the JSON `type` inside each `data:` frame. The gateway
//     sends no `event:` lines at all.
//   - Completion is asserted by response.completed (or response.incomplete,
//     a clean truncation), never inferred. LiteLLM appends `data: [DONE]`,
//     which the protocol does not define: tolerated, never relied on.
//   - LiteLLM can FAKE the stream: time to first token equalled the whole
//     call (17.0s for 1310 tokens), response.created already carried the
//     final usage, and output_item.added carried the complete arguments and
//     text before the deltas replayed them in 5-character pieces. Cause
//     (LiteLLM 1.105.1, not include_cost_in_streaming_usage, first blamed
//     here): a UI-added Azure deployment has custom_llm_provider azure AND
//     model azure/<name>, Router._backend_cost_map_keys registers it as
//     azure/azure/<name>, supports_native_streaming misses, and
//     should_fake_stream buffers. Fixed gateway-side by a catalog alias for
//     azure/<name>; then native (2026-10-19, call ca34ab9a): first byte
//     1.6s, response.created with no usage, token-sized deltas, every event
//     numbered. A gateway without the alias fakes again, so a call's
//     arguments are taken from the deltas (or from .done when no delta
//     came), NEVER also from output_item.added, which would double them.
//   - The assembled result is the response object on response.completed, the
//     authority; the deltas are what the iterator sees on the way. Natively
//     a reasoning item's encrypted_content on output_item.added differs from
//     the one on .done (measured, call ca34ab9a); only the completed
//     response's copy is replayed.

// routeResponses is the Responses route, appended to the configured base URL.
const routeResponses = "/responses"

// responses says this plan goes out on the Responses protocol.
func (pl *wirePlan) responses() bool { return pl.profile.WireAPI == WireResponses }

// route is where this plan's request goes.
func (pl *wirePlan) route() string {
	switch {
	case pl.responses():
		return routeResponses
	case pl.messages():
		return routeMessages
	}
	return routeChat
}

// render builds this plan's body in its protocol's spelling.
func (pl *wirePlan) render() ([]byte, error) {
	switch {
	case pl.responses():
		return renderResponsesBody(pl)
	case pl.messages():
		return renderMessagesBody(pl)
	}
	return renderChatBody(pl)
}

// parse decodes this plan's non-streaming reply.
func (pl *wirePlan) parse(redact redactor, raw json.RawMessage) (*ChatResponse, error) {
	switch {
	case pl.responses():
		return parseResponsesResponseWith(redact, raw)
	case pl.messages():
		return parseMessagesResponseWith(redact, raw)
	}
	return parseChatResponseWith(redact, raw)
}

// renderResponsesBody builds the body for a planned Responses request. The
// render.go invariant holds here too: every capability was decided in plan,
// and this reads wire names only.
func renderResponsesBody(pl *wirePlan) ([]byte, error) {
	req := pl.req
	body := map[string]any{
		"model": pl.profile.WireModelID,
		"input": renderInput(req.Messages),
		"store": false,
	}
	if pl.encryptedReasoning {
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	putSampling(body, pl)
	renderResponsesReasoning(body, req.Reasoning, pl.reasoningSummary)
	if len(req.Tools) > 0 {
		body["tools"] = renderResponsesTools(req.Tools)
	}
	if tc := renderResponsesToolChoice(req.ToolChoice); tc != nil {
		body["tool_choice"] = tc
	}
	if f := renderTextFormat(req.ResponseFormat); f != nil {
		body["text"] = map[string]any{"format": f}
	}
	if pl.stream {
		body["stream"] = true
	}
	putExtra(body, req.ExtraBody)
	return json.Marshal(body)
}

// renderInput encodes the conversation as input items. An assistant turn that
// carries ResponseItems goes out as those items, verbatim and in their order:
// they are the same turn as Text and ToolCalls (plan checked the calls agree)
// plus the reasoning neither of those holds.
func renderInput(ms []Message) []any {
	out := make([]any, 0, len(ms))
	for _, m := range ms {
		switch {
		case len(m.ResponseItems) > 0:
			for _, item := range m.ResponseItems {
				out = append(out, item)
			}
		case m.Role == RoleTool:
			out = append(out, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  toolOutputText(m),
			})
		default:
			if len(m.Parts) > 0 {
				out = append(out, map[string]any{"role": string(m.Role), "content": renderResponsesParts(m.Role, m.Parts)})
			} else if m.Text != "" || len(m.ToolCalls) == 0 {
				out = append(out, map[string]any{"role": string(m.Role), "content": m.Text})
			}
			// A turn built by hand, or from a Chat Completions model: its
			// calls as items, with no reasoning to go before them and no fc_
			// item id. UNMEASURED, and likely REFUSED by a reasoning model
			// under store:false: OpenAI documents "Item 'fc_…' of type
			// 'function_call' was provided without its required 'reasoning'
			// item". Measured accepted is only the Assistant() turn.
			for _, tc := range m.ToolCalls {
				out = append(out, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Name,
					"arguments": tc.Arguments,
				})
			}
		}
	}
	return out
}

// renderResponsesParts spells a multimodal turn. UNMEASURED for images: the
// protocol's input_image takes image_url as a bare STRING, where Chat
// Completions nests it in an object. An assistant turn takes output_text only
// (the API refuses input_text there, naming output_text and refusal), so its
// text parts are spelled that way; plan refuses an image on it.
func renderResponsesParts(role Role, parts []Part) []any {
	textType := "input_text"
	if role == RoleAssistant {
		textType = "output_text"
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		if p.Kind == PartImage {
			out = append(out, map[string]any{"type": "input_image", "image_url": p.URL})
			continue
		}
		out = append(out, map[string]any{"type": textType, "text": p.Text})
	}
	return out
}

// toolOutputText is a tool result as the protocol's output string: Text, or
// the text of its parts. plan refuses an image in a tool result here.
func toolOutputText(m Message) string {
	if len(m.Parts) == 0 {
		return m.Text
	}
	var b strings.Builder
	for _, p := range m.Parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// renderResponsesTools spells the tools flat: no nested "function" object.
func renderResponsesTools(ts []Tool) []any {
	out := make([]any, 0, len(ts))
	for _, t := range ts {
		tool := map[string]any{
			"type": "function",
			"name": t.Name,
			// Always sent: the protocol defaults a function tool to strict
			// (measured, see the head comment), which rejects an open schema.
			"strict": t.Strict,
		}
		if t.Description != "" {
			tool["description"] = t.Description
		}
		if len(t.Parameters) > 0 {
			tool["parameters"] = t.Parameters
		}
		out = append(out, tool)
	}
	return out
}

// renderResponsesToolChoice returns nil when there is nothing to send.
func renderResponsesToolChoice(tc ToolChoice) any {
	switch tc.Mode {
	case ToolChoiceUnset:
		return nil
	case ToolChoiceFunction:
		return map[string]any{"type": "function", "name": tc.Name}
	default:
		return string(tc.Mode)
	}
}

// renderTextFormat is response_format in this protocol's spelling, the schema
// flat beside its name. nil when there is nothing to send.
func renderTextFormat(f ResponseFormat) any {
	switch f.Kind {
	case FormatUnset:
		return nil
	case FormatJSONSchema:
		out := map[string]any{"type": string(FormatJSONSchema), "name": f.Name, "schema": f.Schema}
		if f.Strict {
			out["strict"] = true
		}
		return out
	default:
		return map[string]any{"type": string(f.Kind)}
	}
}

// renderResponsesReasoning writes reasoning.effort and reasoning.summary, and
// no object where neither is asked for. The loader allows only the effort
// control on this protocol, so the knob is a level or the off switch.
func renderResponsesReasoning(body map[string]any, want ReasoningRequest, summary bool) {
	reasoning := map[string]any{}
	switch w := want.(type) {
	case reasoningOff:
		reasoning["effort"] = "none"
	case reasoningEffort:
		reasoning["effort"] = w.level
	}
	if summary {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
}

// wireResponse mirrors the response object, leniently, as wireChatResponse
// does: Azure adds content_filters, phase and more nobody has modelled.
type wireResponse struct {
	Model             string            `json:"model"`
	Status            string            `json:"status"`
	Output            []json.RawMessage `json:"output"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage json.RawMessage `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// wireOutputItem is one entry of output: a reasoning item, a function call or
// an assistant message.
type wireOutputItem struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		// Refusal is the text of a refusal part, the model declining: an
		// answer, as Chat Completions reports it, never "no output".
		Refusal string `json:"refusal"`
	} `json:"content"`
	Summary          json.RawMessage `json:"summary"`
	EncryptedContent string          `json:"encrypted_content"`
}

// itemFields is what decodeResponse reads of each type; a call's id apart,
// which it reads by itself.
var itemFields = partFields{
	"":              nil,
	"message":       {"content"},
	"function_call": {"call_id", "name", "arguments"},
	"reasoning":     {"id", "summary", "encrypted_content"},
}

// turn is one assistant turn decoded from a response object.
type turn struct {
	content, reasoning, finish string
	calls                      []ToolCall
	items                      []json.RawMessage
	usage                      Usage
	model                      string
}

func (t turn) response(raw json.RawMessage) *ChatResponse {
	return &ChatResponse{
		Content:       t.content,
		Reasoning:     t.reasoning,
		ToolCalls:     t.calls,
		FinishReason:  t.finish,
		Usage:         t.usage,
		Model:         t.model,
		Raw:           raw,
		ResponseItems: t.items,
	}
}

// refusedReply is what the accounting keeps of a reply that is no answer: its
// usage, since the endpoint billed it. nil when it reported none.
func refusedReply(t turn) *ChatResponse {
	if !t.usage.Reported() {
		return nil
	}
	return &ChatResponse{Usage: t.usage, Model: t.model}
}

// parseResponsesResponseWith decodes a non-streamed response object. The
// response beside an error is refusedReply's.
func parseResponsesResponseWith(redact redactor, raw json.RawMessage) (*ChatResponse, error) {
	t, err := decodeResponse(redact, raw)
	if err != nil {
		return refusedReply(t), err
	}
	return t.response(raw), nil
}

// errorBody is what the error parser gets for an "error" member found under a
// 200: the member alone, since the parser quotes what it cannot decode and the
// object around it holds the answer. A bare string gets that object: xAI's
// shape is {"code":…,"error":"text"}, the code a sibling of the text.
func errorBody(member json.RawMessage, whole []byte) []byte {
	if len(member) > 0 && member[0] == '"' {
		return whole
	}
	return member
}

// decodeResponse reads a response object, the body of a non-streamed call or
// the `response` of a stream's completed event. A finished reply that is no
// answer returns its usage beside the error.
func decodeResponse(redact redactor, raw json.RawMessage) (turn, error) {
	var w wireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return turn{}, fmt.Errorf("llmwire: %w: decoding response: %w (body: %s)",
			ErrMalformedResponse, err, bodySnippet(redact, raw))
	}
	// A failure under a 200, the gateway's {"error":…} or a failed response.
	if jsonPresent(w.Error) {
		return turn{}, parseAPIErrorWith(redact, 0, errorBody(w.Error, raw))
	}

	t := turn{model: w.Model, usage: parseUsage(w.Usage)}
	var content strings.Builder
	var summaries []string
	// unreplayable records a reasoning item that cannot go back; its calls
	// must not go back alone either (see renderInput). Also a call whose id is
	// unreadable: the rest must not go back as if it were the whole turn.
	unreplayable := false
	var lost lostParts
	for i, rawItem := range w.Output {
		it, err := decodePart[wireOutputItem](rawItem, itemFields)
		if err != nil || it.Type == "" {
			switch {
			case emptyPart(rawItem):
			case rawType(rawItem) == "reasoning":
				// Not lost: the answer beside it is whole.
				unreplayable = true
			case itemFields.holds(rawItem):
				lost.add(fmt.Sprintf("output.%d", i), err)
			}
			continue
		}
		switch it.Type {
		case "reasoning":
			summaries = append(summaries, summaryParts(it.Summary)...)
		case "function_call":
			t.calls = append(t.calls, ToolCall{ID: it.CallID, Type: "function", Name: it.Name,
				Arguments: argumentsText(it.Arguments)})
			// The id is for the replay alone: unreadable, it costs that and not
			// the call.
			var head struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(rawItem, &head) != nil {
				unreplayable = true
			}
			it.ID = head.ID
		case "message":
			content.WriteString(messageText(it))
		}
		item, ok := replayItem(it)
		if ok {
			t.items = append(t.items, item)
		} else if it.Type == "reasoning" {
			unreplayable = true
		}
	}
	if unreplayable {
		// The turn then replays as Text and ToolCalls, like a hand-built one:
		// the reasoning is lost either way, and nothing contradicts itself.
		t.items = nil
	}
	t.content, t.reasoning = content.String(), strings.Join(summaries, summaryBreak)

	switch w.Status {
	case "completed":
		t.finish = "stop"
		if len(t.calls) > 0 {
			t.finish = "tool_calls"
		}
	case "incomplete":
		// Copied in Chat Completions' vocabulary where one exists, so a caller
		// checking for "length" need not know which protocol answered; any
		// other reason verbatim, as an open set.
		reason := "incomplete"
		if w.IncompleteDetails != nil && w.IncompleteDetails.Reason != "" {
			reason = w.IncompleteDetails.Reason
		}
		if reason == "max_output_tokens" {
			reason = "length"
		}
		t.finish = reason
	default:
		// failed without an error object, queued, in_progress: nothing a
		// stateless foreground call should ever see, and never an answer.
		return turn{model: t.model, usage: t.usage}, fmt.Errorf("llmwire: %w: response status %q (body: %s)",
			ErrResponseShape, w.Status, bodySnippet(redact, raw))
	}
	// Before the no-answer check: what it misses may be what was lost.
	if lost.n > 0 {
		return turn{model: t.model, usage: t.usage}, lost.err(int64(len(w.Output)), "output items")
	}
	// A reasoning item alone is no answer: an empty success in all but name.
	if len(t.calls) == 0 && t.content == "" && t.finish == "stop" {
		return turn{model: t.model, usage: t.usage}, fmt.Errorf("llmwire: %w: response carried no answer and no error (body: %s)",
			ErrResponseShape, bodySnippet(redact, raw))
	}
	return t, nil
}

// summaryBreak separates the parts of a reasoning summary (head comment).
const summaryBreak = "\n\n"

// summaryParts lists the texts of a reasoning item's readable summary: none
// unless ChatRequest.ShowReasoning asked for one, and not always then.
func summaryParts(raw json.RawMessage) []string {
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return nil
	}
	var out []string
	for _, p := range parts {
		if p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return out
}

// messageText is an assistant message item's text: its output_text parts and
// any refusal, in order.
func messageText(it wireOutputItem) string {
	var b strings.Builder
	for _, c := range it.Content {
		switch c.Type {
		case "output_text":
			b.WriteString(c.Text)
		case "refusal":
			b.WriteString(c.Refusal)
		}
	}
	return b.String()
}

// replayItem is an output item in the shape the next request's input takes,
// or false for one that cannot go back: a reasoning item without its
// encrypted content or its id would need the server-side state store:false
// forgoes, and an item type this package does not model has no known input
// spelling.
func replayItem(it wireOutputItem) (json.RawMessage, bool) {
	var v any
	switch it.Type {
	case "reasoning":
		if it.EncryptedContent == "" || it.ID == "" {
			return nil, false
		}
		summary := it.Summary
		if !jsonPresent(summary) {
			summary = json.RawMessage("[]")
		}
		v = map[string]any{"type": "reasoning", "id": it.ID, "summary": summary,
			"encrypted_content": it.EncryptedContent}
	case "function_call":
		call := map[string]any{"type": "function_call", "call_id": it.CallID,
			"name": it.Name, "arguments": argumentsText(it.Arguments)}
		// An empty id is refused as input; an absent one is the hand-built
		// shape.
		if it.ID != "" {
			call["id"] = it.ID
		}
		v = call
	case "message":
		// As the plain role form a hand-built turn uses; the output item's
		// own shape (phase, annotations) is not measured as input.
		v = map[string]any{"role": string(RoleAssistant), "content": messageText(it)}
	default:
		return nil, false
	}
	raw, err := json.Marshal(v)
	return raw, err == nil
}

// itemCallIDs lists the ids of the calls among replay items of either
// protocol, in order, for plan's agreement check.
func itemCallIDs(items []json.RawMessage) ([]string, error) {
	ids := []string{}
	for i, raw := range items {
		it, err := decodeItem(i, raw)
		if err != nil {
			return nil, err
		}
		switch it.Type {
		case "function_call":
			ids = append(ids, it.CallID)
		case "tool_use":
			ids = append(ids, it.ID)
		}
	}
	return ids, nil
}

// itemHead is the part of a replay item the agreement and protocol checks read,
// a Responses item and a Messages block alike.
type itemHead struct {
	Type   string `json:"type"`
	Role   string `json:"role"`
	ID     string `json:"id"`
	CallID string `json:"call_id"`
}

// decodeItem reads ResponseItems[i]'s head, refusing anything but an object:
// null decodes into a struct without error, and would go out as a null input
// item.
func decodeItem(i int, raw json.RawMessage) (itemHead, error) {
	var it itemHead
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") || json.Unmarshal(raw, &it) != nil {
		return itemHead{}, fmt.Errorf("ResponseItems[%d] is not a JSON object; append Assistant() unmodified", i)
	}
	return it, nil
}

// responsesEvent is one `data:` frame of a Responses stream. Only what the
// reader dispatches on; the rest stays in the raw frame.
type responsesEvent struct {
	Type        string `json:"type"`
	OutputIndex int    `json:"output_index"`
	// SummaryIndex is the part of a reasoning item's summary a delta is for.
	SummaryIndex int             `json:"summary_index"`
	Delta        string          `json:"delta"`
	Arguments    json.RawMessage `json:"arguments"`
	Item         wireOutputItem  `json:"item"`
	Response     json.RawMessage `json:"response"`
	// Error is the gateway's {"error":…} frame inside a 200.
	Error json.RawMessage `json:"error"`
}

// readResponsesStream consumes a Responses SSE body. The transport rules are
// readStream's, through the same frameMeter: the idle guard re-arms on `data:`
// frames only, Timing shares the caller's clock, and Total is written on every
// return.
func readResponsesStream(body io.Reader, guard *stallGuard, bounds streamBounds, sink func(streamEvent), redact redactor, now func() time.Time, start time.Time) (res StreamResult, err error) {
	defer func() { res.Timing.Total = now().Sub(start) }()
	idle := bounds.idle
	emit := emitter(sink)
	var (
		content, reasoning strings.Builder
		// calls maps output_index to the call's ordinal among function
		// calls, which is the Index a consumer sees.
		calls = map[int]int{}
		// partial is the calls as the deltas built them, returned only when
		// the stream ends without its completed event.
		partial []*callAcc
		// summaryPart is the output item and summary index of the last
		// summary delta.
		summaryPart [2]int
		completed   bool
		frameErr    error
	)

	lines := newSSELines(body, &res)
	meter := newFrameMeter(now, start)
	for {
		payload, ok := lines.next()
		if !ok {
			break
		}
		meter.frame(&res)
		guard.arm(idle)

		if payload == doneMarker {
			// Not part of the protocol; the gateway's. Completion was
			// already asserted or it was not.
			res.Done = true
			break
		}
		var ev responsesEvent
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}

		switch ev.Type {
		case "response.output_text.delta", "response.refusal.delta":
			if ev.Delta != "" {
				content.WriteString(ev.Delta)
				res.Chars += int64(utf8.RuneCountInString(ev.Delta))
				emit(streamEvent{kind: evContent, text: ev.Delta})
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if ev.Delta != "" {
				text := ev.Delta
				if ev.Type == "response.reasoning_summary_text.delta" {
					part := [2]int{ev.OutputIndex, ev.SummaryIndex}
					if reasoning.Len() > 0 && part != summaryPart {
						text = summaryBreak + text
					}
					summaryPart = part
				}
				reasoning.WriteString(text)
				emit(streamEvent{kind: evReasoning, text: text})
			}
		case "response.output_item.added":
			if ev.Item.Type != "function_call" {
				continue
			}
			// The name and id only. A faked stream puts the complete
			// arguments here too, and the deltas then repeat them.
			widenForTools(&idle, bounds, guard)
			ord := len(calls)
			calls[ev.OutputIndex] = ord
			partial = append(partial, &callAcc{call: ToolCall{ID: ev.Item.CallID, Type: "function", Name: ev.Item.Name}})
			var tc toolCallDelta
			tc.Index, tc.ID, tc.Type, tc.Function.Name = ord, ev.Item.CallID, "function", ev.Item.Name
			emit(streamEvent{kind: evToolCall, toolCall: tc})
		case "response.function_call_arguments.delta":
			ord, ok := calls[ev.OutputIndex]
			if !ok || ev.Delta == "" {
				continue
			}
			partial[ord].args.WriteString(ev.Delta)
			emit(streamEvent{kind: evToolCall, toolCall: argsDelta(ord, ev.Delta)})
		case "response.function_call_arguments.done":
			// The whole arguments in one piece, for a stream that sent no
			// deltas; after deltas it would be the second copy.
			ord, ok := calls[ev.OutputIndex]
			if !ok || partial[ord].args.Len() > 0 {
				continue
			}
			if args := argumentsText(ev.Arguments); args != "" {
				partial[ord].args.WriteString(args)
				emit(streamEvent{kind: evToolCall, toolCall: argsDelta(ord, args)})
			}
		case "response.completed", "response.incomplete":
			t, derr := decodeResponse(redact, ev.Response)
			if derr != nil {
				frameErr, res.Usage = derr, t.usage
				break
			}
			completed = true
			res.Content, res.Reasoning, res.ToolCalls = t.content, t.reasoning, t.calls
			res.ResponseItems, res.FinishReason, res.Usage = t.items, t.finish, t.usage
			emit(streamEvent{kind: evFinish, finishReason: t.finish})
		case "response.failed":
			var r wireResponse
			if json.Unmarshal(ev.Response, &r) == nil && jsonPresent(r.Error) {
				frameErr = parseAPIErrorWith(redact, 0, errorBody(r.Error, ev.Response))
			} else {
				frameErr = fmt.Errorf("llmwire: %w: response.failed with no error object", ErrResponseShape)
			}
		case "error":
			frameErr = parseAPIErrorWith(redact, 0, []byte(payload))
		case "":
			if jsonPresent(ev.Error) {
				frameErr = parseAPIErrorWith(redact, 0, errorBody(ev.Error, []byte(payload)))
			}
		}
		if frameErr != nil || completed {
			break
		}
	}

	if !completed {
		// What arrived before the failure, as readStream returns it: the
		// paid-for partial rides beside the error.
		var assembled []ToolCall
		for _, acc := range partial {
			assembled = append(assembled, acc.done())
		}
		res.Content, res.Reasoning, res.ToolCalls = content.String(), reasoning.String(), assembled
	}
	switch {
	case frameErr != nil:
		return res, frameErr
	case completed:
		return res, nil
	case lines.err() != nil:
		return res, lines.err()
	default:
		return res, endedWithout(&res, "response.completed")
	}
}

// argsDelta is an argument fragment for call ord, encoded as the JSON string
// a Chat Completions fragment carries so consumers read both alike.
func argsDelta(ord int, text string) toolCallDelta {
	var tc toolCallDelta
	tc.Index = ord
	tc.Function.Arguments, _ = json.Marshal(text)
	return tc
}
