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
		res, err := collectStream(t, c, req)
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

		// Headers, then no frame at all.
		c = bubbleClient(t, func(w http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, Config{HeaderTimeout: time.Second, IdleTimeout: 50 * time.Millisecond, CallTimeout: 5 * time.Second})
		if _, err = collectStream(t, c, hiRequest()); !errors.Is(err, ErrStreamIdle) {
			t.Fatalf("no frame: err = %v, want ErrStreamIdle", err)
		}

		// The whole call outruns its cap while frames keep arriving.
		lines := make([]string, 0, 200)
		for range 200 {
			lines = append(lines, `data: {"choices":[{"delta":{"content":"."}}]}`)
		}
		c = bubbleClient(t, sseHandler(lines, reply{gap: 5 * time.Millisecond}),
			Config{HeaderTimeout: time.Second, IdleTimeout: time.Second, CallTimeout: 80 * time.Millisecond})
		_, err = collectStream(t, c, hiRequest())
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
	synctest.Test(t, func(t *testing.T) {
		// Now: clientOn would pin the clock, and every figure would be zero.
		c := bubbleClient(t, sseHandler(lines, reply{delay: 10 * time.Millisecond, pauseAfter: 1, pause: 120 * time.Millisecond}),
			Config{IdleTimeout: hangGuard, Now: time.Now})
		res, err := collectStream(t, c, hiRequest())
		if err != nil {
			t.Fatal(err)
		}
		if res.Timing.FirstData != 10*time.Millisecond {
			t.Errorf("Timing.FirstData = %v, want 10ms", res.Timing.FirstData)
		}
		if res.MaxDataGap != 120*time.Millisecond || res.MaxCommentGap != 120*time.Millisecond {
			t.Errorf("MaxDataGap = %v, MaxCommentGap = %v, want the 120ms pause in both", res.MaxDataGap, res.MaxCommentGap)
		}
		if want := int64(len(strings.Join(lines, ""))); res.Bytes != want {
			t.Errorf("Bytes = %d, want %d", res.Bytes, want)
		}
	})
}
