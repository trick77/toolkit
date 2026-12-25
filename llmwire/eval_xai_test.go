package llmwire

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"testing"
	"time"
)

// Live probes for xAI's Responses route (grok-4.7), under the harness in
// eval_harness_test.go. The per-model Responses probes in
// eval_responses_test.go carry the model too (effort set, cap, sampling, tool
// loop, tool choice, structured output, cache containment); these are the
// questions with no table there: the parameters xAI refuses, vision, the
// error body, what a stream carries while the model thinks.
//
// Chat Completions gets one shared probe, ResponsesChatCompletionsTools: xAI
// calls the route deprecated ("New integrations should use Responses."), and
// the profile does not speak it.

const xaiModel = "grok-4.7"

// xaiTestImage is a 64x64 red PNG as a data URL: a 1x1 pixel is a 400 here
// (code invalid_image), which says nothing about vision.
func xaiTestImage(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 220, A: 255}}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// The parameters a consumer sends beside the modelled ones (a seed through
// ExtraBody) and the ones xAI's reasoning guide says its models refuse. Each
// alone, so a 400 names its own cause.
func TestProbe_XaiUnmodelledParameters(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		val  any
	}{
		{"seed-7", "seed", 7},
		{"seed-0", "seed", 0},
		{"seed-negative", "seed", -1},
		{"presence_penalty", "presence_penalty", 1.5},
		{"frequency_penalty", "frequency_penalty", 0.5},
		{"temperature-2", "temperature", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, apiErr := responsesRaw(t, xaiModel, body{"input": "Reply with the single word: ok",
				"reasoning": map[string]any{"effort": "low"}, tc.key: tc.val})
			if apiErr != nil {
				t.Logf("FINDING: %s=%v REFUSED status %d code %q message %q", tc.key, tc.val, apiErr.StatusCode,
					apiErr.Code, apiErr.Message)
				return
			}
			t.Logf("FINDING: %s=%v ACCEPTED", tc.key, tc.val)
		})
	}
}

func TestProbe_XaiImageInput(t *testing.T) {
	raw, apiErr := responsesRaw(t, xaiModel, body{"reasoning": map[string]any{"effort": "low"},
		"input": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "What colour is this square? One word."},
			map[string]any{"type": "input_image", "image_url": xaiTestImage(t)},
		}}}})
	if apiErr != nil {
		t.Logf("FINDING: image input REFUSED status %d code %q => vision: false", apiErr.StatusCode, apiErr.Code)
		return
	}
	resp, err := parseResponsesResponseWith(Redact, raw)
	if err != nil {
		t.Fatalf("FINDING: image input: reply does not parse: %v", err)
	}
	t.Logf("FINDING: image input ACCEPTED (content=%q) => vision: true", Truncate(resp.Content, 40))
}

// The error body, which no xAI page documents: the flat
// {"code":…,"error":"text"}. The parser must name status, code and message
// from it, and a refused key must not come back in the text.
func TestProbe_XaiErrorBody(t *testing.T) {
	good := xaiEndpoint.client(t)

	t.Run("unknown-model", func(t *testing.T) {
		theMeter.reserve(t, xaiModel)
		_, _, err := good.RawPost(context.Background(), routeResponses,
			[]byte(`{"model":"grok-0.0-does-not-exist","input":"ok","store":false}`))
		// Status and code only: the message names the account's team id.
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("FINDING: unknown model: not an APIError: %T", err)
		}
		t.Logf("FINDING: unknown model: status=%d code=%q message chars=%d",
			apiErr.StatusCode, apiErr.Code, len(apiErr.Message))
	})

	t.Run("refused-key", func(t *testing.T) {
		theMeter.reserve(t, xaiModel)
		pv, err := Default().Provider("xai")
		if err != nil {
			t.Fatal(err)
		}
		key := fakeKey("xai", strings.Repeat("0123456789abcdefghij", 4))
		bad := New(Config{BaseURL: pv.BaseURL, APIKey: key, CallTimeout: time.Minute})
		_, _, err = bad.RawPost(context.Background(), routeResponses,
			[]byte(`{"model":"grok-4.7","input":"ok","store":false}`))
		if err == nil {
			t.Fatal("a made-up key was accepted")
		}
		if strings.Contains(err.Error(), key) {
			t.Errorf("the refused key is in the error text")
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			t.Logf("FINDING: refused key: status=%d code=%q type=%q message=%q; ErrAuth=%v",
				apiErr.StatusCode, apiErr.Code, apiErr.Type, apiErr.Message, errors.Is(err, ErrAuth))
			return
		}
		t.Logf("FINDING: refused key: not an APIError: %v", err)
	})
}

// What a stream carries while the model thinks, with and without
// ShowReasoning: a caller's idle guard re-arms on data frames only, so a
// thinking phase with no frames has to fit under it. Shapes only, never text.
func TestProbe_XaiStreamWhileThinking(t *testing.T) {
	c := probeClient(t, xaiModel)
	for _, show := range []bool{false, true} {
		name := "summary-not-asked"
		if show {
			name = "summary-asked"
		}
		t.Run(name, func(t *testing.T) {
			theMeter.reserve(t, xaiModel)
			s, _, err := c.ChatStream(context.Background(), ChatRequest{Model: xaiModel,
				Messages:  []Message{User("Think step by step about whether 2^31-1 is prime, then answer in one sentence.")},
				Reasoning: ReasoningEffort("high"), ShowReasoning: show})
			if err != nil {
				t.Fatalf("FINDING: stream REJECTED: %v", err)
			}
			defer func() { _ = s.Close() }()
			var reasoningEvents, contentEvents int
			var firstReasoning, firstContent time.Duration
			start := time.Now()
			for s.Next() {
				switch s.Event().Kind {
				case EventReasoning:
					if reasoningEvents == 0 {
						firstReasoning = time.Since(start)
					}
					reasoningEvents++
				case EventContent:
					if contentEvents == 0 {
						firstContent = time.Since(start)
					}
					contentEvents++
				}
			}
			res, err := s.Result(), s.Err()
			theMeter.record(xaiModel, res.Usage)
			if err != nil {
				t.Fatalf("FINDING: stream failed: %v", err)
			}
			t.Logf("FINDING: show=%v: reasoning events %d (first after %v, %d chars), content events %d (first after %v), "+
				"frames %d, done=%v, finish %q, first data %v, max data gap %v, total %v, reasoning tokens %d of %d output",
				show, reasoningEvents, firstReasoning.Round(10*time.Millisecond), len(res.Reasoning), contentEvents,
				firstContent.Round(10*time.Millisecond), res.Events, res.Done, res.FinishReason,
				res.Timing.FirstData.Round(10*time.Millisecond), res.MaxDataGap.Round(10*time.Millisecond),
				res.Timing.Total.Round(10*time.Millisecond), Tokens(res.Usage.Output.Reasoning), Tokens(res.Usage.Output.Total))
		})
	}
}
