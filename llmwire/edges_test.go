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
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := newStallGuard(cancel, time.Hour, stallHeaders)
	defer guard.stop()
	body := strings.Join([]string{opusStream[0],
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"s1","name":"web_search","input":{}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"x\"}"}}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"get_weather","input":{}}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Bern\"}"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n"
	var events []streamEvent
	if _, err := readMessagesStream(strings.NewReader(body), guard, streamBounds{idle: time.Hour},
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

// A block or item that does not decode is missing from the replay, and the rest
// must not go back as if it were the whole turn.
func TestReplay_UndecodableItemDropsTheItems(t *testing.T) {
	m, err := parseMessagesResponseWith(Redact, json.RawMessage(
		`{"content":[{"type":"thinking","thinking":7},{"type":"tool_use","id":"t","name":"f","input":{}}],"stop_reason":"tool_use"}`))
	if err != nil || m.ResponseItems != nil || len(m.ToolCalls) != 1 {
		t.Errorf("messages: items %s, calls %v, err %v", m.ResponseItems, m.ToolCalls, err)
	}
	s, err := readMessagesFixture(t, []string{opusStream[0],
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":7}}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":"a"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `data: {"type":"message_stop"}`})
	if err != nil || s.ResponseItems != nil || s.Content != "a" {
		t.Errorf("messages stream: %+v, err %v", s, err)
	}
	for item, replays := range map[string]bool{
		`{"type":"reasoning","id":7}`:       false,
		`{"type":"web_search_call","id":7}`: true, // left out of a replay whole or not
	} {
		r, err := parseResponsesResponseWith(Redact, json.RawMessage(
			`{"status":"completed","output":[`+item+`,{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":"{}"}]}`))
		if err != nil || (r.ResponseItems != nil) != replays || len(r.ToolCalls) != 1 {
			t.Errorf("responses %s: items %s, calls %v, err %v", item, r.ResponseItems, r.ToolCalls, err)
		}
	}
}
