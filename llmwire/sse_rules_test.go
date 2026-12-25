package llmwire

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The transport rules readStream pins for Chat, held to the Responses and
// Messages readers too: the tool-call widening of the idle bound, comments and
// blank lines not re-arming the guard, the byte count, the line cap, and CRLF.

// sseReader runs one protocol's reader over a raw body under a guard that
// never fires, so the parse alone is asserted.
type sseReader func(t *testing.T, body string) (StreamResult, error)

func readResponsesBody(t *testing.T, body string) (StreamResult, error) {
	t.Helper()
	return readResponsesStream(strings.NewReader(body), quietGuard(t), streamBounds{idle: time.Hour}, nil, Redact, time.Now, time.Now())
}

func readMessagesBody(t *testing.T, body string) (StreamResult, error) {
	t.Helper()
	return readMessagesStream(strings.NewReader(body), quietGuard(t), streamBounds{idle: time.Hour}, nil, Redact, time.Now, time.Now())
}

// sseBody joins lines the way sseServer sends them.
func sseBody(lines []string) string {
	return strings.Join(lines, "\n\n") + "\n\n"
}

// collectStream drains one ChatStream and returns its result and error.
func collectStream(t *testing.T, c *Client, req ChatRequest) (StreamResult, error) {
	t.Helper()
	s, _, err := c.ChatStream(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer func() { _ = s.Close() }()
	return s.Collect(nil)
}

// A gap longer than the idle bound but shorter than ToolCallIdleTimeout is a
// stall before the tool call starts and not after it.
func TestToolCallIdleTimeout(t *testing.T) {
	chatRequest := func(msgs ...Message) ChatRequest { return ChatRequest{Model: "glm-5.3-flash", Messages: msgs} }
	for name, tc := range map[string]struct {
		lines     []string
		req       func(...Message) ChatRequest
		toolStart int // index of the frame that starts the tool call
		tool      string
	}{
		"chat":      {toolThenSilence, chatRequest, 1, "create_pdf_file"},
		"responses": {solStream, solRequest, 1, "get_weather"},
		"messages":  {opusStream, opusRequest, 9, "get_weather"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// After the tool call starts, without the bound: a stall.
				pauseInCall := reply{pauseAfter: tc.toolStart, pause: 1500 * time.Millisecond}
				c := bubbleStream(t, 500*time.Millisecond, tc.lines, pauseInCall)
				if _, err := collectStream(t, c, tc.req(User("weather?"))); !errors.Is(err, ErrStreamIdle) {
					t.Fatalf("without the bound: err = %v, want ErrStreamIdle", err)
				}

				// The same silence with the wider one: not a stall.
				c = bubbleStream(t, 500*time.Millisecond, tc.lines, pauseInCall)
				req := tc.req(User("weather?"))
				req.ToolCallIdleTimeout = 10 * time.Second
				res, err := collectStream(t, c, req)
				if err != nil {
					t.Fatalf("with the bound: %v", err)
				}
				if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != tc.tool {
					t.Fatalf("tool calls = %#v", res.ToolCalls)
				}

				// Before any tool call the narrow bound still guards.
				c = bubbleStream(t, 500*time.Millisecond, tc.lines, reply{pauseAfter: 0, pause: time.Minute})
				_, err = collectStream(t, c, req)
				if !errors.Is(err, ErrStreamIdle) {
					t.Fatalf("before the tool call: err = %v, want ErrStreamIdle", err)
				}
				// The wide bound would fire in this silence too: the message tells which did.
				if want := stallIdle + " for 500ms"; !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to name %q", err, want)
				}
			})
		})
	}
}

// One data frame, then only comments and blank lines, each well inside the
// idle bound: the guard still fires, since neither re-arms it.
func TestKeepaliveDoesNotRearm_ResponsesAndMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		first string
		req   func(...Message) ChatRequest
	}{
		"responses": {solStream[0], solRequest},
		"messages":  {opusStream[0], opusRequest},
	} {
		t.Run(name, func(t *testing.T) {
			lines := []string{tc.first}
			for range 10 {
				lines = append(lines, ": ping", "")
			}
			// Fake clock: a client held up past the last line would see the stream
			// end, not the guard.
			synctest.Test(t, func(t *testing.T) {
				c := bubbleStream(t, 200*time.Millisecond, lines, reply{gap: 30 * time.Millisecond})
				_, err := collectStream(t, c, tc.req(User("weather?")))
				if !errors.Is(err, ErrStreamIdle) {
					t.Fatalf("err = %v, want the idle guard", err)
				}
			})
		})
	}
}

// Bytes counts every line read without its newline, comments and event: lines
// included. The fixtures end at the completion frame: the readers stop there,
// so solStream's trailing [DONE] is never read.
func TestStreamResult_Bytes_ResponsesAndMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		read  sseReader
	}{
		"responses": {append([]string{": keepalive", "event: response.created"}, solStream[:len(solStream)-1]...), readResponsesBody},
		"messages":  {append([]string{": keepalive"}, opusStream...), readMessagesBody},
	} {
		t.Run(name, func(t *testing.T) {
			body := sseBody(tc.lines)
			res, err := tc.read(t, body)
			if err != nil {
				t.Fatal(err)
			}
			if want := int64(len(strings.ReplaceAll(body, "\n", ""))); res.Bytes != want {
				t.Errorf("Bytes = %d, want %d", res.Bytes, want)
			}
		})
	}
}

// A line past the scanner cap is a stream cut short: ErrMalformedResponse,
// with what arrived before the cut.
func TestOverlongLineIsMalformedResponse_AllReaders(t *testing.T) {
	long := strings.Repeat("x", maxStreamLine+1)
	for name, tc := range map[string]struct {
		lines []string
		read  sseReader
	}{
		"chat": {[]string{
			`data: {"choices":[{"delta":{"content":"ok"}}]}`,
			`data: {"choices":[{"delta":{"content":"` + long + `"}}]}`,
		}, readFixture},
		"responses": {[]string{
			solStream[0],
			`data: {"type":"response.output_text.delta","output_index":0,"delta":"ok"}`,
			`data: {"type":"response.output_text.delta","output_index":0,"delta":"` + long + `"}`,
		}, readResponsesBody},
		"messages": {[]string{
			opusStream[0],
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + long + `"}}`,
		}, readMessagesBody},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := tc.read(t, sseBody(tc.lines))
			if !errors.Is(err, ErrMalformedResponse) {
				t.Fatalf("err = %v, want ErrMalformedResponse", err)
			}
			if res.Content != "ok" {
				t.Errorf("content = %q, want what arrived before the cut", res.Content)
			}
		})
	}
}

// [DONE] is not part of the Messages protocol: without message_stop the
// stream did not complete.
func TestReadMessagesStream_DoneWithoutMessageStop(t *testing.T) {
	lines := append([]string{}, opusStream[:len(opusStream)-1]...)
	lines = append(lines, doneFrame)
	_, err := readMessagesBody(t, sseBody(lines))
	if !errors.Is(err, ErrMalformedResponse) || !strings.Contains(err.Error(), "without message_stop") {
		t.Fatalf("err = %v, want ErrMalformedResponse without message_stop", err)
	}
}

// A frame that is JSON but not in the shape of an answer took part of the
// answer with it: the partial result comes back beside an error that names the
// field and never the value.
func TestLostFrame_ChatAndMessages(t *testing.T) {
	const (
		chatA     = `data: {"choices":[{"delta":{"content":"a"}}]}`
		chatParts = `data: {"choices":[{"delta":{"content":[{"type":"text","text":"SECRET"}]}}]}`
		chatCall  = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"f","arguments":"{"}}]}}]}`
		chatUsage = `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":7}}`

		msgText  = `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		msgA     = `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`
		msgParts = `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":["SECRET"]}}`
		msgEnd   = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`
		msgStop  = `data: {"type":"message_stop"}`
	)
	msgStart := opusStream[0]
	for name, tc := range map[string]struct {
		read    sseReader
		lines   []string
		want    string // in the error
		content string
		output  int64
	}{
		"chat: content as parts, usage later": {readFixture, []string{chatA, chatParts, chatA, stopFrame, chatUsage, doneFrame},
			"1 of 6 stream frames did not decode, first: choices.delta.content is array", "aa", 7},
		"chat: string tool index": {readFixture, []string{chatCall,
			`data: {"choices":[{"delta":{"content":"SECRET","tool_calls":[{"index":"0","function":{"arguments":"SECRET"}}]}}]}`, stopFrame},
			"choices.delta.tool_calls.index is string", "", 0},
		"chat: number": {readFixture, []string{chatA,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":424242.5}]}}]}`, stopFrame},
			"choices.delta.tool_calls.index is number", "a", 0},
		"chat: choices of another kind": {readFixture, []string{chatA, `data: {"choices":"SECRET"}`, stopFrame},
			"choices is string", "a", 0},
		"chat: finish chunk with usage": {readFixture, []string{chatA,
			`data: {"choices":[{"delta":{"content":["SECRET"]},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":7}}`},
			"choices.delta.content is array", "a", 7},
		"chat: two lost, first named": {readFixture, []string{chatParts, `data: {"choices":"SECRET"}`, stopFrame},
			"2 of 3 stream frames did not decode, first: choices.delta.content is array", "", 0},
		"messages: text delta": {readMessagesBody, []string{msgStart, msgText, msgA, msgParts, msgA, msgEnd, msgStop},
			"1 of 7 stream frames did not decode, first: delta.text is array", "aa", 7},
		"messages: block start": {readMessagesBody, []string{msgStart,
			`data: {"type":"content_block_start","index":"0","content_block":{"type":"text","text":"SECRET"}}`, msgA, msgEnd, msgStop},
			"index is string", "", 7},
		"messages: tool block": {readMessagesBody, []string{msgStart, msgText, msgA,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":424242,"name":"SECRET"}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`, msgStop},
			"1 of 7 stream frames did not decode, first: content_block.id is number", "a", 7},
		"messages: block of another kind": {readMessagesBody, []string{msgStart, msgText, msgA,
			`data: {"type":"content_block_start","index":1,"content_block":"SECRET"}`, msgEnd, msgStop},
			"first: content_block is string", "a", 7},
		"messages: thinking block": {readMessagesBody, []string{msgStart, msgText, msgA,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":424242}}`, msgEnd, msgStop},
			"first: content_block.thinking is number", "a", 7},
		"messages: block without a type": {readMessagesBody, []string{msgStart,
			`data: {"type":"content_block_start","index":0,"content_block":{"text":"SECRET"}}`, msgA, msgEnd, msgStop},
			"1 of 5 stream frames did not decode, first: content_block has no type", "", 7},
		"messages: null block": {readMessagesBody, []string{msgStart,
			`data: {"type":"content_block_start","index":0,"content_block":null}`, msgA, msgA, msgEnd, msgStop},
			"1 of 6 stream frames did not decode, first: content_block has no type", "", 7},
		"messages: no block": {readMessagesBody, []string{msgStart, msgText, msgA,
			`data: {"type":"content_block_start","index":1}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`, msgEnd, msgStop},
			"first: content_block has no type", "a", 7},
		"messages: delta of another kind": {readMessagesBody, []string{msgStart, msgText, msgA,
			`data: {"type":"content_block_delta","index":0,"delta":"SECRET"}`, msgEnd, msgStop},
			"first: delta is string", "a", 7},
		// Without its stop_reason the turn would also fail checkAnswered.
		"messages: message_delta with usage": {readMessagesBody, []string{msgStart, msgText, msgA,
			`data: {"type":"message_delta","delta":{"stop_reason":424242},"usage":{"output_tokens":7}}`, msgStop},
			"delta.stop_reason is number", "a", 7},
		"messages: no message_stop": {readMessagesBody, []string{msgStart, msgText, msgA, msgParts},
			"delta.text is array", "a", 0},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := tc.read(t, sseBody(tc.lines))
			// encoding/json puts array positions into the path, or not, by GOEXPERIMENT.
			if !errors.Is(err, ErrMalformedResponse) || !strings.Contains(strings.ReplaceAll(err.Error(), ".0.", "."), tc.want) {
				t.Fatalf("err = %v, want ErrMalformedResponse with %q", err, tc.want)
			}
			if s := err.Error(); strings.Contains(s, "SECRET") || strings.Contains(s, "4242") {
				t.Errorf("err = %v quotes the frame", err)
			}
			if res.Content != tc.content || Tokens(res.Usage.Output.Total) != tc.output {
				t.Errorf("content %q, output tokens %d; want %q, %d", res.Content, Tokens(res.Usage.Output.Total), tc.content, tc.output)
			}
			if res.ResponseItems != nil {
				t.Errorf("ResponseItems = %s, want none: the turn is incomplete", res.ResponseItems)
			}
		})
	}
}

// An error the endpoint reported, and then a failed read, say more than the
// lost frame; the error counts inside the undecodable frame itself too.
func TestLostFrame_Precedence(t *testing.T) {
	const (
		chatLost = `data: {"choices":[{"delta":{"content":["x"]}}]}`
		msgLost  = `data: {"type":"content_block_delta","index":0,"delta":{"text":["x"]}}`
	)
	overlong := "data: " + strings.Repeat("x", maxStreamLine+1)
	for name, tc := range map[string]struct {
		read  sseReader
		lines []string
		code  string // of the *APIError; empty: the read error, or is
		is    error
	}{
		// The reply is to be discarded and sent again, hole or not.
		"messages: schema broken": {readMessagesBody, []string{msgLost,
			`data: {"type":"message_delta","delta":{"stop_reason":"schema_enforcement_failed"}}`, `data: {"type":"message_stop"}`},
			"", ErrSchemaEnforcement},
		"chat: error frame after":     {readFixture, []string{chatLost, `data: {"error":{"message":"boom","code":"500"}}`}, "500", nil},
		"chat: error in frame":        {readFixture, []string{`data: {"choices":"","error":{"message":"boom","code":"500"}}`}, "500", nil},
		"chat: read error":            {readFixture, []string{chatLost, overlong}, "", nil},
		"messages: error frame after": {readMessagesBody, []string{msgLost, `data: {"type":"error","error":{"type":"overloaded_error","message":"boom"}}`}, "overloaded_error", nil},
		"messages: error in frame":    {readMessagesBody, []string{`data: {"type":"error","index":"x","error":{"type":"overloaded_error","message":"boom"}}`}, "overloaded_error", nil},
		"messages: gateway error":     {readMessagesBody, []string{`data: {"delta":"x","error":{"message":"boom","code":"500"}}`}, "500", nil},
		"messages: error in delta": {readMessagesBody, []string{
			`data: {"type":"content_block_delta","delta":"x","error":{"message":"boom","code":"500"}}`}, "500", nil},
		"messages: read error": {readMessagesBody, []string{msgLost, overlong}, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tc.read(t, sseBody(tc.lines))
			var apiErr *APIError
			switch {
			case tc.is != nil:
				if !errors.Is(err, tc.is) {
					t.Errorf("err = %v, want %v", err, tc.is)
				}
			case tc.code == "":
				if err == nil || !strings.Contains(err.Error(), "reading stream") {
					t.Errorf("err = %v, want the read error", err)
				}
			case !errors.As(err, &apiErr) || apiErr.Code != tc.code:
				t.Errorf("err = %v, want the endpoint's %s", err, tc.code)
			}
		})
	}
}

// What carries no part of the answer is skipped, whatever its shape.
func TestUndecodableFrameWithoutAnswerIsSkipped(t *testing.T) {
	notAnObject := []string{`data: ping`, `data: {"choices":[`, `data: "ping"`, `data: 1`, `data: [1]`, `data: null`}
	for name, tc := range map[string]struct {
		read   sseReader
		lines  []string
		extra  []string
		events int
	}{
		"chat": {readFixture, hiStream,
			append([]string{`data: {"choices":null,"delta":1}`, `data: {"choices":[],"index":"x"}`, `data: {"index":"x"}`,
				`data: {"choices":{ }}`, `data: {"choices":""}`, `data: {"choices":[ ]}`}, notAnObject...), 12},
		// The ping is no event, undecodable or not; an error in a vendor's delta
		// is read no more than in a decodable one.
		"messages": {readMessagesBody, opusStream,
			append([]string{`data: {"type":"vendor_event","index":"x","delta":["y"]}`, `data: {"type":7}`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"vendor_delta","text":["y"]},"error":{"message":"boom"}}`,
				`data: {"type":"ping","index":"x"}`}, notAnObject...), 9},
	} {
		t.Run(name, func(t *testing.T) {
			want, err := tc.read(t, sseBody(tc.lines))
			if err != nil {
				t.Fatal(err)
			}
			got, err := tc.read(t, sseBody(append(append([]string{}, tc.extra...), tc.lines...)))
			if err != nil {
				t.Fatal(err)
			}
			if got.Content != want.Content || !reflect.DeepEqual(got.ToolCalls, want.ToolCalls) || len(got.ResponseItems) != len(want.ResponseItems) {
				t.Errorf("result = %+v, want %+v", got, want)
			}
			if n := int(got.Events - want.Events); n != tc.events {
				t.Errorf("%d extra events, want %d", n, tc.events)
			}
		})
	}
}

// Usage beside empty choices of another kind counts.
func TestReadStream_UsageBesideEmptyChoicesObject(t *testing.T) {
	res, err := readFixture(t, sseBody([]string{stopFrame, `data: {"choices":{ },"usage":{"prompt_tokens":3,"completion_tokens":7}}`, doneFrame}))
	if err != nil || Tokens(res.Usage.Output.Total) != 7 {
		t.Errorf("usage = %+v, err = %v", res.Usage, err)
	}
}

// A vendor's own block type is no part of the answer this package reads, but
// the turn cannot go back without it.
func TestReadMessagesStream_UndecodableVendorBlockIsSkipped(t *testing.T) {
	lines := append([]string{opusStream[0], `data: {"type":"content_block_start","index":9,"content_block":{"type":"vendor_block","id":7}}`},
		opusStream[1:]...)
	res, err := readMessagesBody(t, sseBody(lines))
	if err != nil || res.Content != "Checking." || res.ResponseItems != nil {
		t.Errorf("result = %+v, err = %v; want the answer without items", res, err)
	}
}

// A block that holds nothing and gets no delta is as if never sent.
func TestReadMessagesStream_EmptyBlockIsSkipped(t *testing.T) {
	for _, field := range []string{`,"content_block":null`, `,"content_block":{ }`, ``} {
		lines := append([]string{opusStream[0], `data: {"type":"content_block_start","index":9` + field + `}`,
			`data: {"type":"content_block_delta","index":9,"delta":{"type":"vendor_delta"}}`}, opusStream[1:]...)
		res, err := readMessagesBody(t, sseBody(lines))
		if err != nil || res.FinishReason != "tool_calls" || len(res.ResponseItems) != 3 {
			t.Errorf("%q: result = %+v, err = %v; want the whole turn", field, res, err)
		}
	}
}

// A clash in a field the block's type does not use costs nothing.
func TestReadMessagesStream_ForeignFieldClash(t *testing.T) {
	res, err := readMessagesBody(t, sseBody([]string{opusStream[0],
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"a","data":{"x":1}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"b"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `data: {"type":"message_stop"}`}))
	if err != nil || res.Content != "ab" || len(res.ResponseItems) != 1 || string(res.ResponseItems[0]) != `{"text":"ab","type":"text"}` {
		t.Errorf("result = %+v, items %s, err = %v", res, res.ResponseItems, err)
	}
}

// A caller that stops at EventFinish and closes would never learn of the loss,
// so the event is withheld and the caller reads on to the error.
func TestChatStream_LostFrameWithholdsFinish(t *testing.T) {
	release := make(chan struct{})
	head := sseHandler([]string{
		`data: {"choices":[{"delta":{"content":["x"]}}]}`,
		`data: {"choices":[{"delta":{"content":"good"}}]}`,
		stopFrame,
		`data: {"choices":[{"delta":{"content":"marker"}}]}`,
	}, reply{})
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		head(w, r)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	s, _, err := streamClient(t, srv.URL).ChatStream(context.Background(), hiRequest())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var texts []string
	for s.Next() {
		ev := s.Event()
		if ev.Kind == EventFinish {
			t.Fatal("EventFinish before the loss is reportable")
		}
		texts = append(texts, ev.Text)
		if ev.Text == "marker" { // the finish_reason frame is behind us
			close(release)
		}
	}
	if got := strings.Join(texts, " "); got != "good marker" {
		t.Errorf("events = %q", got)
	}
	if err := s.Close(); !errors.Is(err, ErrMalformedResponse) {
		t.Errorf("Close() = %v, want ErrMalformedResponse", err)
	}
}

// The recovery tail runs on this ending as on every other: the markup is cut
// and its call recovered beside the error. Only the held finish event is not
// sent.
func TestLostFrame_RecoveryTailStillRuns(t *testing.T) {
	res, events, _, err := readSSE(t, sseBody([]string{
		`data: {"choices":[{"delta":{"content":"hi <tool_invocation name=\"f\" arguments={\"x\":1} />"}}]}`,
		`data: {"choices":[{"delta":{"content":["x"]}}]}`, stopFrame,
	}), readOpts{recovery: true, keepErr: true})
	if !errors.Is(err, ErrMalformedResponse) {
		t.Fatalf("err = %v, want ErrMalformedResponse", err)
	}
	if len(res.ToolCalls) != 1 || strings.Contains(res.Content, "tool_invocation") {
		t.Errorf("result = %+v, want the call recovered", res)
	}
	if slices.ContainsFunc(events, func(ev streamEvent) bool { return ev.kind == evFinish }) {
		t.Error("finish event sent for a turn with a hole")
	}
}

// The loss reaches a caller through Collect and through the iterator.
func TestChatStream_LostFrameSurfaces(t *testing.T) {
	chatLines := []string{`data: {"choices":[{"delta":{"content":["x"]}}]}`, hiStream[0], hiStream[1]}
	msgLines := append(append([]string{}, opusStream[:9]...),
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":["x"]}}`)
	msgLines = append(msgLines, opusStream[9:]...)
	for name, tc := range map[string]struct {
		lines   []string
		req     ChatRequest
		content string
	}{
		"chat":     {chatLines, hiRequest(), "hi"},
		"messages": {msgLines, opusRequest(User("weather?")), "Checking."},
	} {
		t.Run(name, func(t *testing.T) {
			c := streamClient(t, sseServer(t, tc.lines).URL)
			res, err := collectStream(t, c, tc.req)
			if !errors.Is(err, ErrMalformedResponse) || res.Content != tc.content || !res.Usage.Reported() {
				t.Errorf("Collect: %+v, err = %v", res, err)
			}

			s, _, err := c.ChatStream(context.Background(), tc.req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			finish := false
			for s.Next() {
				finish = finish || s.Event().Kind == EventFinish
			}
			if err := s.Err(); !errors.Is(err, ErrMalformedResponse) {
				t.Errorf("Err() = %v, want ErrMalformedResponse", err)
			}
			if finish || s.Result().ResponseItems != nil {
				t.Errorf("finish event %v, items %s; want neither", finish, s.Result().ResponseItems)
			}
		})
	}
}

// A complete stream with CRLF line endings parses to what the LF one does.
func TestCRLFLineEndings_AllReaders(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		read  sseReader
	}{
		"chat":      {toolThenSilence, readFixture},
		"responses": {solStream, readResponsesBody},
		"messages":  {opusStream, readMessagesBody},
	} {
		t.Run(name, func(t *testing.T) {
			lf := sseBody(tc.lines)
			want, err := tc.read(t, lf)
			if err != nil {
				t.Fatalf("LF: %v", err)
			}
			got, err := tc.read(t, strings.ReplaceAll(lf, "\n", "\r\n"))
			if err != nil {
				t.Fatalf("CRLF: %v", err)
			}
			for _, r := range []*StreamResult{&want, &got} {
				r.Timing, r.MaxDataGap, r.MaxCommentGap = Timing{}, 0, 0
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("CRLF result = %+v\nLF result   = %+v", got, want)
			}
			if got.Content == "" && len(got.ToolCalls) == 0 {
				t.Errorf("CRLF result carries nothing: %+v", got)
			}
		})
	}
}
