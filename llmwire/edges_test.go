package llmwire

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// callEvents keeps the tool-call events, which a consumer joins by Index.
func callEvents(events []streamEvent) (out []toolCallDelta) {
	for _, ev := range events {
		if ev.kind == evToolCall {
			out = append(out, ev.toolCall)
		}
	}
	return out
}

// The early name is the first tag's; the first call parsed can be another one.
func TestReadStream_EarlyNameOfAnotherBlockIsRenamed(t *testing.T) {
	for name, deltas := range map[string][2]string{
		"first tag malformed": {`<tool_invocation name="a" arguments=oops />`, `<tool_invocation name="b" arguments={"x":1} />`},
		"other syntax first":  {`<tool_invocation name="a" arguments={"y":2} />`, `<tool_call><function=b><parameter=x>1</parameter></function></tool_call>`},
	} {
		res, events, _, _ := readSSE(t, frames(contentDelta(deltas[0]), contentDelta(deltas[1])), readOpts{recovery: true})
		names := map[string]string{}
		for _, tc := range callEvents(events) {
			if tc.Function.Name != "" {
				names[tc.ID] = tc.Function.Name
			}
		}
		if len(res.ToolCalls) == 0 {
			t.Fatalf("%s: no calls", name)
		}
		for _, call := range res.ToolCalls {
			if names[call.ID] != call.Name {
				t.Errorf("%s: events name %s %q, the result %q", name, call.ID, names[call.ID], call.Name)
			}
		}
	}
}

// Native calls win, so markup beside one is no call and gets no event: its
// Index 0 is the native call's.
func TestReadStream_MarkupAfterANativeCallIsNotAnnounced(t *testing.T) {
	_, events, _, _ := readSSE(t, frames(
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"a","arguments":"{}"}}]}}]}`,
		contentDelta("<tool_call><function=b></function></tool_call>"),
	), readOpts{recovery: true})
	if calls := callEvents(events); len(calls) != 1 || calls[0].ID != "call_1" {
		t.Errorf("tool-call events = %+v, want the native one", calls)
	}
}

// A marker quoted in an argument is no block of its own.
func TestReadStream_QuotedMarkerIsNotALostBlock(t *testing.T) {
	for _, text := range []string{
		`<tool_invocation name="draw" arguments={"prompt": "a <tool_invocation> tag"} />`,
		`<tool_call><function=draw><parameter=prompt>a <tool_call> tag</parameter></function></tool_call>`,
	} {
		res, _, warnings, _ := readSSE(t, frames(contentDelta(text)), readOpts{recovery: true})
		if len(res.ToolCalls) != 1 || len(warnings) != 1 || strings.Contains(warnings[0].Details, "did not parse") {
			t.Errorf("%s: calls %+v, warnings %v", text, res.ToolCalls, warnings)
		}
	}
	// A whole block without a function name is lost, and counted.
	_, _, warnings, _ := readSSE(t, frames(contentDelta(
		`<tool_call><function=a></function></tool_call><tool_call>nothing</tool_call>`)), readOpts{recovery: true})
	if len(warnings) != 1 || !strings.Contains(warnings[0].Details, "1 of 2 blocks did not parse") {
		t.Errorf("nameless block: warnings %v", warnings)
	}
}

// A server tool's input is not the caller's call: tool call 0 is the tool_use.
func TestReadMessagesStream_ServerToolInputIsNoCall(t *testing.T) {
	body := sseBody([]string{opusStream[0],
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"s1","name":"web_search","input":{}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"x\"}"}}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"get_weather","input":{}}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Bern\"}"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `data: {"type":"message_stop"}`,
	})
	var events []streamEvent
	if _, err := readMessagesStream(strings.NewReader(body), quietGuard(t), streamBounds{idle: time.Hour},
		func(ev streamEvent) { events = append(events, ev) }, Redact, time.Now, time.Now()); err != nil {
		t.Fatal(err)
	}
	args := ""
	for _, tc := range callEvents(events) {
		args += tc.argumentsDelta()
	}
	if args != `{"city":"Bern"}` {
		t.Errorf("argument fragments of call 0 = %s", args)
	}
}

// Naming the base's own provider again changes no host.
func TestFromEnv_sameProviderKeepsNoAPIKey(t *testing.T) {
	reg := registryFrom(t, chatHead+"    provider: local\n    no_api_key: true\n"+
		"  - id: r\n    base: m\n    provider: local\n    wire_model_id: alias\n")
	if p, _ := reg.Lookup("r"); !p.NoAPIKey {
		t.Error("the route lost no_api_key")
	}
}

func TestNewRegistry_EmbeddingsDeclareNoWireAPI(t *testing.T) {
	_, err := NewRegistry([]byte("profiles:\n  - id: e\n    endpoint: embeddings\n    wire_api: chat_completions\n" +
		"    verified: measured\n    embedding: {default_dimensions: 8}\n"))
	if err == nil || !strings.Contains(err.Error(), "wire_api") {
		t.Errorf("err = %v", err)
	}
}

// Whether a proxy passes an in-place system turn is untested, whichever way
// the route was declared.
func TestResolve_GatewayRouteHoistsSystemTurns(t *testing.T) {
	base := mustLookup(t, Default(), "claude-opus-5-6")
	if !base.MidConversationSystem {
		t.Fatal("the base no longer sends system turns in place")
	}
	if route := (Profile{ID: "r", Base: base.ID, Gateway: "litellm", Provider: "litellm"}).resolve(*base); route.MidConversationSystem {
		t.Error("a gateway route sends system turns in place")
	}
}

// The image BestEffort dropped cannot be the reason to refuse the request.
func TestPlan_BestEffortImageOnAToolResult(t *testing.T) {
	reg := registryFrom(t, "profiles:\n  - id: m\n    wire_api: responses\n    max_tokens_param: max_output_tokens\n"+
		"    verified: measured\n    tools: {supported: true, format: native, tool_choice_values: [auto]}\n")
	c := New(Config{BaseURL: "http://example.com", Registry: reg})
	result := Message{Role: RoleTool, ToolCallID: "c1", Parts: []Part{
		{Kind: PartText, Text: "a chart"}, {Kind: PartImage, URL: "data:image/png;base64,AAAA"}}}
	req := ChatRequest{Model: "m", BestEffort: true, Messages: []Message{
		User("q"), {Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Type: "function", Name: "draw", Arguments: "{}"}}}, result}}
	warnings, err := c.Validate(req)
	if err != nil || len(warnings) == 0 {
		t.Errorf("warnings = %v, err = %v; want the image dropped with a warning", warnings, err)
	}
	req.BestEffort = false
	var ue *UnsupportedError
	if _, err := c.Validate(req); !errors.As(err, &ue) {
		t.Errorf("without BestEffort: err = %v", err)
	}
}

// A line and the version it stands for are one model in the counters too.
func TestStats_LineCountsAsItsVersion(t *testing.T) {
	srv := jsonServer(t, http.StatusOK, opusRound2)
	c := clientOn(t, srv.URL)
	for _, model := range []string{"claude-opus", "claude-opus-5-6"} {
		if _, _, err := c.Chat(context.Background(), ChatRequest{Model: model, Messages: []Message{User("q")}}); err != nil {
			t.Fatal(err)
		}
	}
	if s := c.Stats().Models; len(s) != 1 || s["claude-opus-5-6"].Calls != 2 {
		t.Errorf("stats = %+v, want both calls under the version", s)
	}
}

func TestCost_UnsetTimeIsLeftOut(t *testing.T) {
	b, err := json.Marshal(Cost{})
	if err != nil || strings.Contains(string(b), "applied_at") {
		t.Errorf("%s, %v", b, err)
	}
}

// A block or item of the answer that does not decode, or does not say what it
// is, fails a whole reply as it fails a stream. The error names the place, never
// the value, and what was billed is kept beside it.
func TestLostPart_WholeReplies(t *testing.T) {
	const (
		text   = `{"type":"text","text":"a"}`
		msg    = `{"type":"message","content":[{"type":"output_text","text":"a"}]}`
		noType = `{"text":"SECRET"}`
	)
	messages := func(stop string, blocks ...string) string {
		return `{"content":[` + strings.Join(blocks, ",") + `],"stop_reason":"` + stop + `","usage":{"input_tokens":3,"output_tokens":7}}`
	}
	responses := func(status string, items ...string) string {
		return `{"status":"` + status + `","output":[` + strings.Join(items, ",") + `],"usage":{"input_tokens":3,"output_tokens":7}}`
	}
	for name, tc := range map[string]struct {
		parse    func(redactor, json.RawMessage) (*ChatResponse, error)
		body     string
		sentinel error
		want     string // in the error
	}{
		"messages: text": {parseMessagesResponseWith, messages("end_turn", text, `{"type":"text","text":["SECRET"]}`),
			ErrMalformedResponse, "1 of 2 content blocks did not decode, first: content.1.text is array"},
		"messages: thinking": {parseMessagesResponseWith, messages("end_turn", `{"type":"thinking","thinking":424242}`, text),
			ErrMalformedResponse, "content.0.thinking is number"},
		"messages: redacted_thinking": {parseMessagesResponseWith, messages("end_turn", `{"type":"redacted_thinking","data":{"x":"SECRET"}}`, text),
			ErrMalformedResponse, "content.0.data is object"},
		"messages: tool_use, no other answer": {parseMessagesResponseWith, messages("tool_use", `{"type":"tool_use","id":424242,"name":"SECRET"}`),
			ErrMalformedResponse, "content.0.id is number"},
		"messages: unreadable, two lost": {parseMessagesResponseWith, messages("end_turn", `"SECRET"`, text, `{"type":424242}`),
			ErrMalformedResponse, "2 of 3 content blocks did not decode, first: content.0 is string"},
		// The clash that lost the block is named, not the one that did not matter.
		"messages: two clashes": {parseMessagesResponseWith, messages("end_turn", text, `{"id":7,"type":"text","text":["SECRET"]}`),
			ErrMalformedResponse, "content.1.text is array"},
		"messages: no type": {parseMessagesResponseWith, messages("end_turn", text, noType),
			ErrMalformedResponse, "content.1 has no type"},
		// The checks a loss goes ahead of, and the one it does not.
		"messages: no answer left": {parseMessagesResponseWith, messages("end_turn", noType), ErrMalformedResponse, "content.0 has no type"},
		"messages: no stop_reason": {parseMessagesResponseWith, messages("", noType), ErrMalformedResponse, "content.0 has no type"},
		"messages: schema broken":  {parseMessagesResponseWith, messages("schema_enforcement_failed", noType, text), ErrSchemaEnforcement, ""},

		"responses: message": {parseResponsesResponseWith, responses("completed", msg, `{"type":"message","content":"SECRET"}`),
			ErrMalformedResponse, "1 of 2 output items did not decode, first: output.1.content is string"},
		"responses: function_call": {parseResponsesResponseWith, responses("completed", msg, `{"type":"function_call","call_id":424242,"name":"SECRET"}`),
			ErrMalformedResponse, "output.1.call_id is number"},
		"responses: unreadable": {parseResponsesResponseWith, responses("completed", `["SECRET"]`, msg),
			ErrMalformedResponse, "output.0 is array"},
		"responses: no type": {parseResponsesResponseWith, responses("completed", msg, noType),
			ErrMalformedResponse, "output.1 has no type"},
		"responses: no answer left": {parseResponsesResponseWith, responses("completed", noType), ErrMalformedResponse, "output.0 has no type"},
		"responses: incomplete":     {parseResponsesResponseWith, responses("incomplete", noType), ErrMalformedResponse, "output.0 has no type"},
		"responses: bad status":     {parseResponsesResponseWith, responses("queued", `{"type":"message","content":7}`), ErrResponseShape, "queued"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := tc.parse(Redact, json.RawMessage(tc.body))
			if !errors.Is(err, tc.sentinel) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %v with %q", err, tc.sentinel, tc.want)
			}
			if s := err.Error(); strings.Contains(s, "SECRET") || strings.Contains(s, "4242") {
				t.Errorf("err = %v quotes the reply", err)
			}
			if resp == nil || Tokens(resp.Usage.Output.Total) != 7 || resp.Content != "" || resp.ToolCalls != nil {
				t.Errorf("beside the error: %+v, want the usage alone", resp)
			}
		})
	}
}

// The deltas already delivered come back beside the error, no finish event
// goes out, and the usage counts.
func TestReadResponsesStream_LostItemInCompleted(t *testing.T) {
	res, events, err := readResponsesSSE(t, []string{
		`data: {"type":"response.output_text.delta","output_index":0,"delta":"par"}`,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":"SECRET"}],` +
			`"usage":{"input_tokens":3,"output_tokens":7}}}`})
	if !errors.Is(err, ErrMalformedResponse) || !strings.Contains(err.Error(), "output.0.content is string") {
		t.Errorf("err = %v", err)
	}
	if res.Content != "par" || Tokens(res.Usage.Output.Total) != 7 || res.ResponseItems != nil {
		t.Errorf("result = %+v, want the partial and the usage", res)
	}
	if len(events) != 1 || events[0].kind != evContent {
		t.Errorf("events = %+v, want the one delta", events)
	}
}

// A block or item that is skipped is missing from the replay, and the rest must
// not go back as if it were the whole turn, unless what was skipped held
// nothing.
func TestReplay_SkippedItems(t *testing.T) {
	const thinking = `{"type":"thinking","thinking":"x","signature":"s"}`
	for block, items := range map[string]int{
		`{"type":"vendor_block","id":7}`: 0, // not ours to read
		`null`:                           2,
		`{ }`:                            2,
	} {
		m, err := parseMessagesResponseWith(Redact, json.RawMessage(
			`{"content":[`+thinking+`,`+block+`,{"type":"tool_use","id":"t","name":"f","input":{}}],"stop_reason":"tool_use"}`))
		if err != nil || len(m.ResponseItems) != items || len(m.ToolCalls) != 1 {
			t.Errorf("messages %s: items %s, calls %v, err %v", block, m.ResponseItems, m.ToolCalls, err)
		}
	}
	const reasoning = `{"type":"reasoning","id":"rs","encrypted_content":"x"}`
	for item, items := range map[string]int{
		`{"type":"reasoning","id":7}`: 0, // the answer beside it is whole
		`null`:                        2,
		`{ }`:                         2,
		// Never replayed, whole or not.
		`{"type":"web_search_call","id":7}`: 2,
		// The clash is in a field the replay does not read.
		`{"type":"reasoning","id":"r2","encrypted_content":"y","content":"z"}`: 3,
	} {
		r, err := parseResponsesResponseWith(Redact, json.RawMessage(
			`{"status":"completed","output":[`+reasoning+`,`+item+`,{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":"{}"}]}`))
		if err != nil || len(r.ResponseItems) != items || len(r.ToolCalls) != 1 {
			t.Errorf("responses %s: items %s, calls %v, err %v", item, r.ResponseItems, r.ToolCalls, err)
			continue
		}
		if items > 0 && !strings.Contains(string(r.ResponseItems[0]), `"encrypted_content":"x"`) {
			t.Errorf("responses %s: first item %s, want the reasoning", item, r.ResponseItems[0])
		}
	}
}

// A clash in a field the part's type does not use costs nothing: the part is
// read from the fields it does use, and replayed from them.
func TestForeignFieldClash_WholeReplies(t *testing.T) {
	for name, tc := range map[string]struct {
		block, content, reasoning, args string
		item                            string
	}{
		"text":              {`{"type":"text","text":"b","data":{"x":1}}`, "b", "", "", `{"text":"b","type":"text"}`},
		"key case":          {`{"type":"text","Text":"b","data":{"x":1}}`, "b", "", "", `{"text":"b","type":"text"}`},
		"thinking":          {`{"type":"thinking","thinking":"t","signature":"s","id":7}`, "", "t", "", `{"signature":"s","thinking":"t","type":"thinking"}`},
		"redacted_thinking": {`{"type":"redacted_thinking","data":"d","text":7}`, "", "", "", `{"data":"d","type":"redacted_thinking"}`},
		"tool_use":          {`{"type":"tool_use","id":"t","name":"f","input":{"q":"<a>"},"text":7}`, "", "", `{"q":"<a>"}`, `{"id":"t","input":{"q":"\u003ca\u003e"},"name":"f","type":"tool_use"}`},
	} {
		m, err := parseMessagesResponseWith(Redact, json.RawMessage(
			`{"content":[`+tc.block+`,{"type":"text","text":"."}],"stop_reason":"max_tokens"}`))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		args := ""
		if len(m.ToolCalls) == 1 {
			args = m.ToolCalls[0].Arguments
		}
		if m.Content != tc.content+"." || m.Reasoning != tc.reasoning || args != tc.args ||
			len(m.ResponseItems) != 2 || string(m.ResponseItems[0]) != tc.item {
			t.Errorf("%s: %+v, items %s", name, m, m.ResponseItems)
		}
	}

	const msg = `{"type":"message","id":7,"content":[{"type":"output_text","text":"b"}]}`
	for call, items := range map[string]int{
		`{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":"{}","content":"x"}`: 2,
		// The id is for the replay alone.
		`{"type":"function_call","id":7,"call_id":"c","name":"f","arguments":"{}"}`: 0,
	} {
		r, err := parseResponsesResponseWith(Redact, json.RawMessage(`{"status":"completed","output":[`+msg+`,`+call+`]}`))
		if err != nil || r.Content != "b" || len(r.ToolCalls) != 1 || r.ToolCalls[0].ID != "c" || r.ToolCalls[0].Arguments != "{}" {
			t.Errorf("responses %s: %+v, err %v", call, r, err)
			continue
		}
		if len(r.ResponseItems) != items || (items > 0 && !strings.Contains(string(r.ResponseItems[1]), `"id":"fc"`)) {
			t.Errorf("responses %s: items %s, want %d", call, r.ResponseItems, items)
		}
	}
}
