package llmwire

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// Readings: lastData t1, frame 1 at t2, frame 2 at t3, [DONE] at t4, the
// deferred Total at t5. FirstData counts from start, not from the first reading.
func TestReadStream_TimingFromClock(t *testing.T) {
	body := `data: {"choices":[{"delta":{"content":"a"}}]}

data: {"choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}

data: [DONE]

`
	now, start := stepClock()
	res, _, _, err := readSSE(t, body, readOpts{keepErr: true, clock: now, start: start})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Timing.FirstData != 2*time.Second {
		t.Errorf("FirstData = %v, want 2s", res.Timing.FirstData)
	}
	if res.Timing.Total != 5*time.Second {
		t.Errorf("Total = %v, want 5s", res.Timing.Total)
	}
	// Headers is the caller's to set; the parser never saw them.
	if res.Timing.Headers != 0 {
		t.Errorf("Headers = %v, want 0 from the parser", res.Timing.Headers)
	}
}

// A stream that dies without finish_reason is an error, and the partial result
// that rides back with it still says how long the call took: that figure beside
// the named bound is what settles whether the bound or the endpoint was wrong.
func TestReadStream_TimingSetOnErrorPath(t *testing.T) {
	body := `data: {"choices":[{"delta":{"content":"a"}}]}

`
	now, start := stepClock()
	res, _, _, err := readSSE(t, body, readOpts{keepErr: true, clock: now, start: start})
	if err == nil {
		t.Fatal("expected a truncation error")
	}
	if res.Timing.FirstData != 2*time.Second || res.Timing.Total != 3*time.Second {
		t.Errorf("Timing = %+v, want FirstData 2s, Total 3s", res.Timing)
	}
}

// Headers covers the pause before the status line, FirstData the one before the
// first data frame, Total the body up to [DONE]: on both streaming entry points.
func TestStreams_TimingCoversEachPhase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Now: clientOn would pin the clock.
		c := bubbleClient(t, sseHandler([]string{
			": keepalive",
			`data: {"choices":[{"delta":{"content":"a"}}]}`,
			stopFrame,
			doneFrame,
		}, reply{delay: 30 * time.Millisecond, gap: 20 * time.Millisecond}), Config{Now: time.Now})
		want := Timing{Headers: 30 * time.Millisecond, FirstData: 50 * time.Millisecond, Total: 90 * time.Millisecond}

		res, err := c.RawStream(context.Background(), []byte(`{}`), nil)
		if err != nil || res.Timing != want {
			t.Errorf("RawStream: Timing = %+v, err %v, want %+v", res.Timing, err, want)
		}
		res, err = collectStream(t, c, hiRequest())
		if err != nil || res.Timing != want {
			t.Errorf("ChatStream: Timing = %+v, err %v, want %+v", res.Timing, err, want)
		}
	})
}

// A non-2xx answer is an error, and the result beside it still carries how long
// the endpoint took to say so: a 503 after 45s against a 60s header bound is a
// margin, not nothing.
func TestRawStream_NonOKCarriesHeadersTiming(t *testing.T) {
	srv := jsonServer(t, http.StatusServiceUnavailable, "")
	now, _ := stepClock()
	c := New(Config{BaseURL: srv.URL, Now: now})
	res, err := c.RawStream(context.Background(), []byte(`{}`), nil)
	if err == nil {
		t.Fatal("expected an error for 503")
	}
	if res.Timing.Headers != time.Second || res.Timing.Total != time.Second {
		t.Errorf("Timing = %+v, want Headers and Total 1s from the stepping clock", res.Timing)
	}
}

// A non-streaming route withholds headers until the answer is ready, so Headers
// is the model's whole latency and FirstData has nothing to measure.
func TestChat_TimingHeadersIsTheAnswerLatency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delay = 30 * time.Millisecond
		c := bubbleClient(t, func(w http.ResponseWriter, _ *http.Request) {
			reply{delay: delay}.preamble(w, "application/json", http.StatusOK)
			_, _ = w.Write([]byte(goodCompletion))
		}, Config{Now: time.Now})
		resp, _, err := c.Chat(context.Background(), hiRequest())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := (Timing{Headers: delay, Total: delay}); resp.Timing != want {
			t.Errorf("Timing = %+v, want %+v", resp.Timing, want)
		}
	})
}

// Two batches, each 1s to the headers and 2s in all on the stepping clock: the
// call's Timing is the sum, not the last batch.
func TestEmbed_TimingSumsOverBatches(t *testing.T) {
	srv, _ := embedServer(t, false)
	now, _ := stepClock()
	c := New(Config{BaseURL: srv.URL, Now: now})
	resp, _, err := c.Embed(context.Background(), EmbedRequest{Model: "text-embedding-3-small", Inputs: inputs(embedBatchSize + 1)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Timing.Headers != 2*time.Second || resp.Timing.Total != 4*time.Second {
		t.Errorf("Timing = %+v, want Headers 2s, Total 4s summed over two batches", resp.Timing)
	}
}
