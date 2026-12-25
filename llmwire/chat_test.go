package llmwire

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestChat_HappyPath(t *testing.T) {
	srv := jsonServer(t, 200, goodCompletion)
	resp, warnings, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %v", warnings)
	}
	if resp.Content != "hello" || resp.Reasoning != "thought" || resp.FinishReason != "stop" {
		t.Errorf("response = %+v", resp)
	}
	if resp.Model != "glm-5.3-flash" {
		t.Errorf("model = %q", resp.Model)
	}
	if len(resp.Raw) == 0 {
		t.Error("Raw is empty; an unmodelled field would be unrecoverable")
	}
	// Lanes, and the cost priced from them: (258-192)*150 + 192*30 + 100*500.
	if resp.Usage.Input.CacheRead == nil || *resp.Usage.Input.CacheRead != 192 {
		t.Errorf("cache read = %v", resp.Usage.Input.CacheRead)
	}
	if resp.Usage.Cost.Provenance != FromTable || resp.Usage.Cost.NanoUSD != 65_660 {
		t.Errorf("cost = %+v, want a from-table 65660", resp.Usage.Cost)
	}
	// A non-streaming call sends no stream key.
	var body map[string]any
	if err := json.Unmarshal(srv.lastBody(), &body); err != nil {
		t.Fatalf("request body: %v", err)
	}
	if body["stream"] != nil {
		t.Error("a non-streaming call sent stream")
	}
}

// A refusal returns before any socket opens. The handler failing the test is the
// assertion.
func TestChat_RefusalNeverReachesTheNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a refused request was sent anyway")
	}))
	t.Cleanup(srv.Close)

	_, _, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:     "glm-5.3-flash",
		Messages:  []Message{User("hi")},
		Reasoning: ReasoningOff(),
	})
	var unsup *UnsupportedError
	if !errors.As(err, &unsup) {
		t.Fatalf("error = %T %v, want *UnsupportedError", err, err)
	}
}

// An error object delivered under a 200. Read as an empty success it would look
// like a model that answered with nothing.
func TestChat_ErrorInsideA200IsSurfaced(t *testing.T) {
	srv := jsonServer(t, 200, `{"error":{"message":"thinking cannot be disabled","code":"1210"}}`)
	_, _, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T %v, want *APIError", err, err)
	}
	if apiErr.Code != "1210" {
		t.Errorf("code = %q, want the dispatchable code", apiErr.Code)
	}
}

// A 200 with neither choices nor an error object. Indexing choices[0] here would
// panic in production on a body some endpoint really sends.
func TestChat_NoChoicesIsAnErrorNotAPanic(t *testing.T) {
	srv := jsonServer(t, 200, `{"model":"glm-5.3-flash","choices":[]}`)
	_, _, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	if err == nil || !strings.Contains(err.Error(), "no choices") {
		t.Fatalf("error = %v, want it to name the missing choices", err)
	}
	if !errors.Is(err, ErrResponseShape) {
		t.Fatalf("errors.Is(%v, ErrResponseShape) = false", err)
	}
}

// Parsed leniently: nulls where the spec says objects, an unknown finish reason,
// an unmodelled field. None of these may fail a completion the caller paid for.
func TestChat_LenientDecoding(t *testing.T) {
	body := `{
      "model": "mimo-v2.6-pro",
      "id": "chatcmpl-x",
      "some_new_field": {"nested": true},
      "choices": [{"finish_reason": "repetition_truncation",
                   "message": {"content": null, "reasoning": "thought", "tool_calls": null}}],
      "usage": null
    }`
	srv := jsonServer(t, 200, body)
	resp, warnings, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "mimo-v2.6-pro",
		Messages: []Message{User("hi")},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.FinishReason != "repetition_truncation" {
		t.Errorf("finish_reason = %q; the set is open and vendor values pass through",
			resp.FinishReason)
	}
	// The second spelling of the reasoning field, as the stream parser also reads.
	if resp.Reasoning != "thought" {
		t.Errorf("reasoning = %q", resp.Reasoning)
	}
	// No usage reported: not zero, unknown — so the call is unpriced and says so.
	if resp.Usage.Input.Total != nil {
		t.Errorf("usage was invented: %+v", resp.Usage.Input)
	}
	if resp.Usage.Cost.Provenance != Unpriced {
		t.Errorf("cost = %+v, want unpriced", resp.Usage.Cost)
	}
	if len(warnings) != 1 {
		t.Errorf("warnings = %v, want one saying the cost is unknown", warnings)
	}
}

// Tool calls are assembled from the nested wire shape.
func TestChat_ToolCalls(t *testing.T) {
	body := `{
      "model": "mimo-v2.6-pro",
      "choices": [{"finish_reason": "tool_calls", "message": {"content": "",
        "tool_calls": [{"id": "call_1", "type": "function",
                        "function": {"name": "search", "arguments": "{\"q\":\"x\"}"}}]}}],
      "usage": {"prompt_tokens": 10, "completion_tokens": 5}
    }`
	srv := jsonServer(t, 200, body)
	resp, _, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "mimo-v2.6-pro",
		Messages: []Message{User("hi")},
		Tools:    []Tool{{Name: "search"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", resp.ToolCalls)
	}
	tc := resp.ToolCalls[0]
	if tc.ID != "call_1" || tc.Name != "search" || tc.Arguments != `{"q":"x"}` {
		t.Errorf("tool call = %+v", tc)
	}
}

// A body that is not JSON at all — a proxy's HTML error page under a 200 — names
// what answered instead of producing a bare "invalid character '<'".
func TestChat_UnparseableBodyCarriesTheEvidence(t *testing.T) {
	srv := jsonServer(t, 200, "<html><body>502 Bad Gateway</body></html>")
	_, _, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "502 Bad Gateway") {
		t.Errorf("error = %v, want the body quoted", err)
	}
}

// Status codes keep their existing classification, which Chat must not swallow.
func TestChat_RateLimitKeepsRetryAfter(t *testing.T) {
	srv := jsonServer(t, http.StatusTooManyRequests, `{"error":{"message":"slow down","code":"rate_limit"}}`,
		reply{header: map[string]string{"Retry-After": "17"}})
	_, _, err := clientOn(t, srv.URL).Chat(context.Background(), ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("error = %T %v, want *RateLimitError", err, err)
	}
	if rl.RetryAfter != 17*time.Second {
		t.Errorf("RetryAfter = %v", rl.RetryAfter)
	}
}

// A non-streaming call that never gets headers names the bound that fired. Before
// RawPost armed the guard this was an unnamed context deadline, which is the one
// thing the split bounds exist to avoid.
//
// The bound here is the WHOLE-CALL cap, not the header timeout: on this route the
// endpoint withholds headers until the answer is complete, so the header bound
// would be a latency limit in disguise (measurement: rawCall).
func TestChat_HeaderStallIsNamed(t *testing.T) {
	srv := serve(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })

	c := New(Config{
		BaseURL:     srv.URL,
		Registry:    Default(),
		CallTimeout: 60 * time.Millisecond,
	})
	_, _, err := c.Chat(context.Background(), ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if !strings.Contains(err.Error(), stallHeaders) {
		t.Errorf("error = %v, want it to name %q", err, stallHeaders)
	}
	// The duration named must be the one that was armed, the 60ms call cap. This
	// once reported the client's header bound instead, a number that never applied
	// on this route.
	if strings.Contains(err.Error(), DefaultHeaderTimeout.String()) {
		t.Errorf("error = %v, names the %s header bound, which was never armed here", err, DefaultHeaderTimeout)
	}
}

// The header guard and the call cap expire together on a non-streaming call;
// whichever wins, a call that never got headers is named a header stall. This
// is the losing half of that race, set up directly (it flaked CI one run in
// many).
func TestExplain_CapBeforeGuardStillNamesTheHeaderStall(t *testing.T) {
	c := New(Config{BaseURL: "http://unused", Registry: Default(), CallTimeout: 60 * time.Millisecond})
	call, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	waiting := newStallGuard(func() {}, time.Hour, stallHeaders)
	defer waiting.stop()
	err := c.explain(context.Background(), call, waiting, context.DeadlineExceeded)
	if !errors.Is(err, ErrNoResponseHeaders) || !errors.Is(err, ErrCallCap) || !strings.Contains(err.Error(), "60ms") {
		t.Errorf("awaiting headers: %v, want both a header stall and the 60ms call cap", err)
	}

	// Headers came (the guard re-armed for the body): only the cap.
	reading := newStallGuard(func() {}, time.Hour, stallHeaders)
	defer reading.stop()
	reading.arm(time.Hour)
	err = c.explain(context.Background(), call, reading, context.DeadlineExceeded)
	if errors.Is(err, ErrNoResponseHeaders) || !errors.Is(err, ErrCallCap) {
		t.Errorf("reading the body: %v, want the call cap alone", err)
	}
}

// A non-streaming answer slower than the HEADER bound but inside the call cap must
// still succeed (measurement: rawCall).
func TestChat_SlowAnswerIsNotAHeaderStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The shipped bounds: past the 60s header bound, inside the call cap.
		c := bubbleClient(t, func(w http.ResponseWriter, _ *http.Request) {
			reply{delay: 64 * time.Second}.preamble(w, "application/json", http.StatusOK)
			_, _ = w.Write([]byte(goodCompletion))
		}, Config{})
		resp, _, err := c.Chat(context.Background(), hiRequest())
		if err != nil {
			t.Fatalf("a slow but successful answer failed: %v", err)
		}
		if resp.Content != "hello" {
			t.Errorf("content = %q", resp.Content)
		}
	})
}

// A cancelled parent context stays a cancellation, not a misreported call cap.
func TestChat_ParentCancellationIsNotACallCap(t *testing.T) {
	srv := jsonServer(t, 200, goodCompletion)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := clientOn(t, srv.URL).Chat(ctx, ChatRequest{
		Model:    "glm-5.3-flash",
		Messages: []Message{User("hi")},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "call cap") {
		t.Errorf("error = %v, want the caller's cancellation rather than a cap", err)
	}
}
