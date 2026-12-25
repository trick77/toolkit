package llmwire

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// What a failed or odd reply cost: an unknown figure is Unpriced with a
// warning, and a reported one is never lost with the error.

// message_start counts one output token before the model has written any. Read
// as the total, a cut stream is priced at one token and a budget cap never
// sees the rest.
func TestChatStreamMessages_CutStreamIsNotPricedFromThePlaceholder(t *testing.T) {
	for name, lines := range map[string][]string{
		"cut":                 opusStream[:9],
		"unreadable end lane": append(append([]string(nil), opusStream[:9]...), `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":109.5}}`, `data: {"type":"message_stop"}`),
	} {
		s, _, err := streamClient(t, sseServer(t, lines).URL).ChatStream(context.Background(), opusRequest(User("weather?")))
		if err != nil {
			t.Fatal(err)
		}
		res, _ := s.Collect(nil)
		if res.Usage.Output.Total != nil || res.Usage.Cost.Provenance != Unpriced {
			t.Errorf("%s: output %d, cost %+v, want an unknown output and no price", name,
				Tokens(res.Usage.Output.Total), res.Usage.Cost)
		}
		if Tokens(res.Usage.Input.Total) != 455 {
			t.Errorf("%s: input = %d, want the reported 455", name, Tokens(res.Usage.Input.Total))
		}
		if ws := s.Warnings(); len(ws) == 0 || ws[len(ws)-1].Feature != "cost" {
			t.Errorf("%s: warnings = %v, want the missing price named", name, ws)
		}
	}
}

func TestReadResponsesStream_UsageSurvivesAnEmptyAnswer(t *testing.T) {
	res, _, err := readResponsesSSE(t, []string{`data: {"type":"response.completed","response":{"status":"completed",` +
		`"output":[],"usage":{"input_tokens":1000,"output_tokens":5000}}}`})
	if !errors.Is(err, ErrResponseShape) || Tokens(res.Usage.Input.Total) != 1000 || Tokens(res.Usage.Output.Total) != 5000 {
		t.Errorf("usage = %+v, err = %v, want the reported tokens beside ErrResponseShape", res.Usage, err)
	}
}

// A refused reply was billed all the same, so Stats has to say so.
func TestChat_RefusedReplyIsAccounted(t *testing.T) {
	for name, tc := range map[string]struct {
		body     string
		req      ChatRequest
		sentinel error
	}{
		"messages": {`{"content":[{"type":"text","text":"{}"}],"stop_reason":"schema_enforcement_failed",` +
			`"usage":{"input_tokens":10,"output_tokens":16000}}`, opusRequest(User("x")), ErrSchemaEnforcement},
		"responses": {`{"status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":16000}}`,
			solRequest(User("x")), ErrResponseShape},
		"messages, lost block": {`{"content":[{"type":"text","text":"a"},{"type":"text","text":7}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":10,"output_tokens":16000}}`, opusRequest(User("x")), ErrMalformedResponse},
		"responses, lost item": {`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"a"}]},` +
			`{"type":"function_call","name":7}],"usage":{"input_tokens":10,"output_tokens":16000}}`,
			solRequest(User("x")), ErrMalformedResponse},
	} {
		c := clientOn(t, jsonServer(t, http.StatusOK, tc.body).URL)
		resp, _, err := c.Chat(context.Background(), tc.req)
		if resp != nil || !errors.Is(err, tc.sentinel) {
			t.Fatalf("%s: resp %v, err %v", name, resp, err)
		}
		for _, m := range c.Stats().Models {
			if m.OutputTokens != 16000 || m.UnpricedCalls != 0 || m.UnreportedCalls != 0 {
				t.Errorf("%s: stats = %+v, want the billed call counted", name, m)
			}
		}
	}
}

// A usage object this package cannot count may still carry the gateway's price.
func TestReadStream_KeepsAnUncountableUsageObject(t *testing.T) {
	for name, usage := range map[string]string{
		"fractional count": `{"prompt_tokens":12.5,"cost":0.01}`,
		"cost only":        `{"cost":0.01}`,
	} {
		res, err := readFixture(t, `data: {"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}],"usage":`+usage+"}\n\ndata: [DONE]\n\n")
		if err != nil {
			t.Fatal(err)
		}
		if nano, ok, err := costFromUsageBody(res.Usage); !ok || err != nil || nano != 10_000_000 {
			t.Errorf("%s: cost = %d, %v, %v, want the reported cent", name, nano, ok, err)
		}
	}
	// A countable object is never replaced by an uncountable one.
	res, err := readFixture(t, `data: {"choices":[],"usage":{"prompt_tokens":12}}`+"\n\n"+
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{}}`+"\n\ndata: [DONE]\n\n")
	if err != nil || Tokens(res.Usage.Input.Total) != 12 {
		t.Errorf("usage = %+v, err = %v, want the counted object kept", res.Usage, err)
	}
}

func TestParseUsage_NegativeTotalAloneIsNotReported(t *testing.T) {
	if parseUsage([]byte(`{"prompt_tokens":-1,"total_tokens":-1}`)).Reported() {
		t.Error("an object of negative counts reads as reported")
	}
}

func TestEmbed_CarriesTheTier(t *testing.T) {
	reg := registryFrom(t, embedHead+`    cost:
      input: 1
      tiers:
        - {name: long, min_input_tokens: 1, multiplier_permille: 2000}
`+goodProvenance)
	srv := jsonServer(t, http.StatusOK, `{"data":[{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":5}}`)
	resp, _, err := clientOn(t, srv.URL, Config{Registry: reg}).Embed(context.Background(), EmbedRequest{Model: "e", Inputs: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.Cost.Tier != "long" || resp.Usage.Cost.NanoUSD != 10_000 {
		t.Errorf("cost = %+v, want the doubled price to name its tier", resp.Usage.Cost)
	}
}

func TestEmbed_EmptyVectorIsRefused(t *testing.T) {
	if _, err := parseEmbedResponseWith(Redact, []byte(`{"data":[{"index":0,"embedding":[]}]}`), 1); !errors.Is(err, ErrResponseShape) {
		t.Errorf("err = %v, want ErrResponseShape", err)
	}
}

// userinfo in a base URL that does not parse, lost its scheme, or reads as a
// port and a path is still a password.
func TestBaseURL_UserinfoNeverPrints(t *testing.T) {
	for _, raw := range []string{
		"https://user:hunter2@host:80x/v1", "https://user:hunter2@gw example/v1", "user:hunter2@gw.example/v1",
		"https://user:123/hunter2@gw.example/v1", "https://user:123?hunter2@gw.example/v1", "https://user:123#hunter2@gw.example/v1",
	} {
		if got := redactURL(raw); strings.Contains(got, "123") {
			t.Errorf("redactURL = %q, want no head of the password", got)
		}
		if got := redactURL(raw); strings.Contains(got, "hunter2") {
			t.Errorf("redactURL = %q", got)
		}
		if err := validateBaseURL(raw, false); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("validateBaseURL: %v", err)
		}
		if strings.Contains(raw, "user:123") {
			continue // parses, so a call would dial the host "user"
		}
		_, _, err := clientOn(t, raw).Chat(context.Background(), hiRequest())
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Chat: %v", err)
		}
	}
}
