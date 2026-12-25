package llmwire

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var toolThenSilence = []string{
	`data: {"choices":[{"delta":{"reasoning_content":"thinking"}}]}`,
	`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"create_pdf_file","arguments":""}}]}}]}`,
	`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"blocks\":[]}"}}]},"finish_reason":"tool_calls"}]}`,
	`data: [DONE]`,
}

func drain(t *testing.T, c *Client, req ChatRequest) (StreamResult, error) {
	t.Helper()
	stream, _, err := c.ChatStream(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer stream.Close()
	for stream.Next() {
	}
	return stream.Result(), stream.Err()
}

// The silence after the tool name trips the idle guard without the per-request
// bound and passes with it.
func TestToolCallIdleTimeout_WidensAfterFirstFragment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silence := reply{pauseAfter: 1, pause: 1500 * time.Millisecond}
		_, err := drain(t, bubbleStream(t, 500*time.Millisecond, toolThenSilence, silence), hiRequest())
		if !errors.Is(err, ErrStreamIdle) {
			t.Fatalf("without the bound: err = %v, want ErrStreamIdle", err)
		}
		if !strings.Contains(err.Error(), "stream idle for 500ms") {
			t.Errorf("message = %q, want the bound named", err)
		}

		req := hiRequest()
		req.ToolCallIdleTimeout = 10 * time.Second
		res, err := drain(t, bubbleStream(t, 500*time.Millisecond, toolThenSilence, silence), req)
		if err != nil {
			t.Fatalf("with the bound: %v", err)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Arguments != `{"blocks":[]}` {
			t.Fatalf("tool calls = %#v", res.ToolCalls)
		}
	})
}

// The narrow bound still guards the phase BEFORE a tool call: silence during
// reasoning is a stall whatever the per-request bound says.
func TestToolCallIdleTimeout_DoesNotWidenBeforeAToolCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := bubbleStream(t, 500*time.Millisecond, toolThenSilence, reply{pauseAfter: 0, pause: time.Minute})
		req := hiRequest()
		req.ToolCallIdleTimeout = 10 * time.Second
		_, err := drain(t, c, req)
		if !errors.Is(err, ErrStreamIdle) {
			t.Fatalf("err = %v, want ErrStreamIdle", err)
		}
		// The wide bound would fire in this silence too: the message tells which did.
		if !strings.Contains(err.Error(), "stream idle for 500ms") {
			t.Errorf("message = %q, want the narrow bound", err)
		}
	})
}

// Inline markup means the same silence on the model that emits it, so the gate
// seeing a marker widens too.
func TestToolCallIdleTimeout_WidensOnInlineMarker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := []string{
			`data: {"choices":[{"delta":{"content":"<tool_call>\n<function=create_pdf_file>"}}]}`,
			`data: {"choices":[{"delta":{"content":"<parameter=blocks>[]</parameter></function></tool_call>"},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		c := bubbleStream(t, 500*time.Millisecond, lines, reply{pauseAfter: 0, pause: 1500 * time.Millisecond})
		req := ChatRequest{Model: "mimo-v2.6-pro", Messages: []Message{User("hi")}, ToolCallIdleTimeout: 10 * time.Second}
		res, err := drain(t, c, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "create_pdf_file" {
			t.Fatalf("tool calls = %#v", res.ToolCalls)
		}
	})
}

func TestBoundSentinels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Headers never arrive.
		c := bubbleClient(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			Config{HeaderTimeout: 50 * time.Millisecond, IdleTimeout: time.Second, CallTimeout: 5 * time.Second})
		_, _, err := c.ChatStream(context.Background(), hiRequest())
		if !errors.Is(err, ErrNoResponseHeaders) || !strings.Contains(err.Error(), "no response headers within 50ms") {
			t.Fatalf("headers: err = %v", err)
		}

		// The whole call outruns its cap while frames keep arriving.
		lines := make([]string, 0, 200)
		for i := 0; i < 200; i++ {
			lines = append(lines, `data: {"choices":[{"delta":{"content":"."}}]}`)
		}
		c = bubbleClient(t, sseHandler(lines, reply{gap: 5 * time.Millisecond}),
			Config{HeaderTimeout: time.Second, IdleTimeout: time.Second, CallTimeout: 80 * time.Millisecond})
		_, err = drain(t, c, hiRequest())
		if !errors.Is(err, ErrCallCap) || !strings.Contains(err.Error(), "exceeded the 80ms call cap") {
			t.Fatalf("cap: err = %v", err)
		}
	})
}

// A gateway that sends its 502 and then stalls the page holds the call for the
// idle bound, not the whole-call cap, and the status still comes back.
func TestChat_StalledErrorBodyEndsAtTheIdleBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := bubbleClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, Config{IdleTimeout: 5 * time.Second, CallTimeout: 2 * time.Minute})
		start := time.Now()
		_, _, err := c.Chat(context.Background(), hiRequest())
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
			t.Errorf("err = %v, want the 502", err)
		}
		if took := time.Since(start); took != 5*time.Second {
			t.Errorf("the call took %v, want the 5s idle bound", took)
		}
	})
}

func TestStreamResult_TimingMetrics(t *testing.T) {
	lines := []string{
		`: keepalive`,
		`data: {"choices":[{"delta":{"content":"a"}}]}`,
		`data: {"choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}
	// The pause after the first data frame starts once the client has read it: a
	// client the machine holds up would otherwise see a shorter one.
	resume := make(chan struct{})
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i, line := range lines {
			if i == 2 {
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = w.Write([]byte(line + "\n\n"))
			_ = http.NewResponseController(w).Flush()
		}
	})
	// Not streamClient: that pins the clock for pricing, and the timing figures
	// share it.
	c := New(Config{BaseURL: srv.URL, IdleTimeout: hangGuard})
	start := time.Now()
	stream, _, err := c.ChatStream(context.Background(), hiRequest())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Next() {
		t.Fatalf("no first event: %v", stream.Err())
	}
	firstSeen := time.Since(start)
	time.Sleep(120 * time.Millisecond)
	close(resume)
	for stream.Next() {
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	res := stream.Result()
	if res.Timing.FirstData <= 0 || res.Timing.FirstData > firstSeen {
		t.Errorf("Timing.FirstData = %v, want it positive and within the %v the first event took", res.Timing.FirstData, firstSeen)
	}
	if res.MaxDataGap < 120*time.Millisecond {
		t.Errorf("MaxDataGap = %v, want at least the 120ms pause", res.MaxDataGap)
	}
	if res.MaxCommentGap < 120*time.Millisecond {
		t.Errorf("MaxCommentGap = %v, want at least the 120ms pause", res.MaxCommentGap)
	}
	if want := int64(len(strings.Join(lines, ""))); res.Bytes != want {
		t.Errorf("Bytes = %d, want %d", res.Bytes, want)
	}
}
