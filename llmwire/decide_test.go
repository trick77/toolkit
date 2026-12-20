package llmwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// decideRequest asks one question of each kind. Its texts are markers: none of
// them may reach a log line.
func decideRequest() DecideRequest {
	return DecideRequest{
		Model: "gpt-6-luna",
		Input: "secret-input",
		Questions: []Question{
			PredicateQuestion("damaged", "Is the item damaged?"),
			ChoiceQuestion("team", "Which team?", Option{Value: "billing", Description: "Invoices."}, Option{Value: "shipping"}),
			ScoreQuestion("severity", "How severe?", Level{Label: "cosmetic", Description: "Looks only."}, Level{Label: "degraded"}, Level{Label: "blocked"}),
		},
	}
}

// The three answers to decideRequest, the distributions deliberately out of
// order: the reference promises an order for answers, not for these.
const (
	predicateAnswer = `{"type":"predicate","name":"damaged","probability":0.95}`
	choiceAnswer    = `{"type":"choice","name":"team","choice":"shipping","confidence":0.8,
		"probabilities":[{"value":"shipping","probability":0.9},{"value":"billing","probability":0.1}]}`
	scoreAnswer = `{"type":"score","name":"severity","score":1.1,"confidence":0.55,
		"probabilities":[{"value":2,"label":"blocked","probability":0.2},{"value":0,"label":"cosmetic","probability":0.1},{"value":1,"label":"degraded","probability":0.7}]}`
	decideUsage = `{"input_tokens":2000,"input_tokens_details":{"cached_tokens":1000,"cache_write_tokens":400},
		"output_tokens":7,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":2007}`
)

func decideReply(answers ...string) string {
	return `{"model":"gpt-6-luna","answers":[` + strings.Join(answers, ",") + `],"usage":` + decideUsage + `}`
}

func TestDecide_RendersEveryKind(t *testing.T) {
	srv := jsonServer(t, 200, decideReply(predicateAnswer, choiceAnswer, scoreAnswer))
	if _, _, err := clientOn(t, srv.URL).Decide(context.Background(), decideRequest()); err != nil {
		t.Fatal(err)
	}
	if r := srv.last(); r.Method != http.MethodPost || r.URL.Path != "/decisions" {
		t.Errorf("sent %s %s", r.Method, r.URL.Path)
	}
	want := `{"input":"secret-input","model":"gpt-6-luna","questions":[` +
		`{"instructions":"Is the item damaged?","name":"damaged","type":"predicate"},` +
		`{"choices":[{"description":"Invoices.","value":"billing"},{"value":"shipping"}],"instructions":"Which team?","name":"team","type":"choice"},` +
		`{"instructions":"How severe?","levels":[{"description":"Looks only.","label":"cosmetic"},{"label":"degraded"},{"label":"blocked"}],"name":"severity","type":"score"}]}`
	if got := string(srv.lastBody()); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}
}

func TestDecide_ReadsEveryKind(t *testing.T) {
	srv := jsonServer(t, 200, decideReply(predicateAnswer, choiceAnswer, scoreAnswer))
	c := clientOn(t, srv.URL)
	resp, warnings, err := c.Decide(context.Background(), decideRequest())
	if err != nil || len(warnings) != 0 {
		t.Fatalf("Decide: %v, warnings %v", err, warnings)
	}
	want := []Answer{
		{Name: "damaged", Kind: QuestionPredicate, Probability: ptr(0.95)},
		{Name: "team", Kind: QuestionChoice, Choice: "shipping", Confidence: ptr(0.8),
			Options: []OptionProbability{{"billing", 0.1}, {"shipping", 0.9}}},
		{Name: "severity", Kind: QuestionScore, Score: ptr(1.1), Confidence: ptr(0.55),
			Levels: []LevelProbability{{"cosmetic", 0.1}, {"degraded", 0.7}, {"blocked", 0.2}}},
	}
	if !reflect.DeepEqual(resp.Answers, want) {
		t.Errorf("answers = %+v", resp.Answers)
	}
	if resp.Model != "gpt-6-luna" || Tokens(resp.Usage.Input.Total) != 2000 || Tokens(resp.Usage.Input.NoCache) != 600 {
		t.Errorf("model %q, usage %+v", resp.Model, resp.Usage)
	}
	// 600 x 0.10 + 1000 x 0.01 + 400 x 0.125 per million; output is free.
	if cost := resp.Usage.Cost; cost.Provenance != FromTable || cost.NanoUSD != 120_000 || cost.AppliedAt != testStart {
		t.Errorf("cost = %+v, want 120000 nano from the table", cost)
	}
	if m := c.Stats().Models["gpt-6-luna"]; m.Calls != 1 || m.Errors != 0 || m.CostNanoUSD != 120_000 {
		t.Errorf("stats = %+v", m)
	}
}

// Microsoft's model goes through the gateway in OpenAI's spelling, listed or
// not, at the gateway's price. Without one the call is unpriced, not free.
func TestDecide_MicrosoftThroughTheGateway(t *testing.T) {
	for _, tc := range []struct{ models, wire string }{
		{"microsoft-decision-1.1=gw-decision", "gw-decision"},
		{"microsoft-decision-1.1", "microsoft-decision-1.1"},
		{"gpt-5.4-mini", "microsoft-decision-1.1"},
		{"", "microsoft-decision-1.1"},
	} {
		for _, priced := range []bool{true, false} {
			t.Run(fmt.Sprintf("%q priced %v", tc.models, priced), func(t *testing.T) {
				var header map[string]string
				want := Cost{Provenance: Unpriced}
				if priced {
					header = map[string]string{litellmCostHeader: "2.604e-06"}
					want = Cost{Provenance: Reported, NanoUSD: 2604}
				}
				srv := jsonServer(t, 200, decideReply(predicateAnswer, choiceAnswer, scoreAnswer), reply{header: header})
				c, err := FromEnv("microsoft-decision-1.1", Config{Lookup: mapLookup(gatewayEnv(srv.URL+"/v1", tc.models))})
				if err != nil {
					t.Fatal(err)
				}
				req := decideRequest()
				req.Model = "microsoft-decision-1.1"
				resp, _, err := c.Decide(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				var sent struct{ Model string }
				if err := json.Unmarshal(srv.lastBody(), &sent); err != nil || sent.Model != tc.wire {
					t.Errorf("sent model %q, %v", sent.Model, err)
				}
				if path := srv.last().URL.Path; path != "/v1/decisions" {
					t.Errorf("sent to %s", path)
				}
				if got := resp.Usage.Cost; len(resp.Answers) != 3 || got.Provenance != want.Provenance || got.NanoUSD != want.NanoUSD {
					t.Errorf("answers %+v, cost %+v", resp.Answers, got)
				}
			})
		}
	}
}

// Over 272K input tokens the whole call bills at twice the input rates.
func TestDecide_LongContextTier(t *testing.T) {
	body := `{"model":"gpt-6-luna","answers":[` + predicateAnswer + `],"usage":{"input_tokens":300000,"output_tokens":0}}`
	req := decideRequest()
	req.Questions = req.Questions[:1]
	resp, _, err := clientOn(t, jsonServer(t, 200, body).URL).Decide(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if c := resp.Usage.Cost; c.Tier != "long-context" || c.NanoUSD != 60_000_000 {
		t.Errorf("cost = %+v", c)
	}
}

// One refused question leaves the others answered, and holds no figure that
// could be read as a 0.
func TestDecide_OneRefusedQuestion(t *testing.T) {
	srv := jsonServer(t, 200, decideReply(`{"type":"refusal","name":"damaged"}`, choiceAnswer, scoreAnswer))
	resp, _, err := clientOn(t, srv.URL).Decide(context.Background(), decideRequest())
	if err != nil {
		t.Fatal(err)
	}
	if want := (Answer{Name: "damaged", Kind: QuestionPredicate, Refused: true}); !reflect.DeepEqual(resp.Answers[0], want) {
		t.Errorf("refused answer = %+v", resp.Answers[0])
	}
	if resp.Answers[1].Refused || resp.Answers[1].Choice != "shipping" || resp.Answers[2].Score == nil {
		t.Errorf("the other answers = %+v", resp.Answers[1:])
	}
}

// Rounding past the ends of a range is no broken reply, and neither is a
// distribution that does not sum to exactly 1.
func TestDecide_RoundingIsNoMismatch(t *testing.T) {
	body := decideReply(`{"type":"predicate","name":"damaged","probability":1.0000001}`, choiceAnswer,
		`{"type":"score","name":"severity","score":2.0000001,"probabilities":[{"value":0,"label":"cosmetic","probability":-0.0000001},
		{"value":1,"label":"degraded","probability":0},{"value":2,"label":"blocked","probability":0.98}]}`)
	if _, _, err := clientOn(t, jsonServer(t, 200, body).URL).Decide(context.Background(), decideRequest()); err != nil {
		t.Error(err)
	}
}

// Every way a reply can fail to answer what was asked is ErrResponseShape with
// no response, and the tokens it was billed for still reach Stats.
func TestDecide_MismatchedAnswersAreRefused(t *testing.T) {
	swap := func(answer, old, repl string) string {
		t.Helper()
		if !strings.Contains(answer, old) {
			t.Fatalf("fixture has no %s", old)
		}
		return strings.Replace(answer, old, repl, 1)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"missing", decideReply(predicateAnswer, choiceAnswer), "asked 3 questions and got 2"},
		{"extra", decideReply(predicateAnswer, choiceAnswer, scoreAnswer, predicateAnswer), "got 4 answers"},
		{"none", decideReply(), "got 0 answers"},
		{"out of order", decideReply(choiceAnswer, predicateAnswer, scoreAnswer), "answer 0 does not carry its question's name"},
		{"misnamed", decideReply(swap(predicateAnswer, "damaged", "other"), choiceAnswer, scoreAnswer), "name"},
		{"unnamed", decideReply(swap(predicateAnswer, `"damaged"`, "null"), choiceAnswer, scoreAnswer), "name"},
		{"misnamed refusal", decideReply(`{"type":"refusal","name":null}`, choiceAnswer, scoreAnswer), "name"},
		{"wrong kind", decideReply(swap(choiceAnswer, "team", "damaged"), choiceAnswer, scoreAnswer), "answer 0 is not the predicate"},
		{"unknown kind", decideReply(`{"type":"essay","name":"damaged"}`, choiceAnswer, scoreAnswer), "is not the predicate"},
		{"no kind", decideReply(`{"name":"damaged","probability":1}`, choiceAnswer, scoreAnswer), "no readable type"},
		{"not an object", decideReply(`7`, choiceAnswer, scoreAnswer), "no readable type"},
		{"no probability", decideReply(`{"type":"predicate","name":"damaged"}`, choiceAnswer, scoreAnswer), "no probability"},
		{"probability as a percentage", decideReply(swap(predicateAnswer, "0.95", "95"), choiceAnswer, scoreAnswer), "outside 0 to 1"},
		{"negative option", decideReply(predicateAnswer, swap(choiceAnswer, `"probability":0.1`, `"probability":-3`), scoreAnswer), "outside 0 to 1"},
		{"level above 1", decideReply(predicateAnswer, choiceAnswer, swap(scoreAnswer, `"probability":0.7`, `"probability":1.5`)), "outside 0 to 1"},
		{"score above the top level", decideReply(predicateAnswer, choiceAnswer, swap(scoreAnswer, `"score":1.1`, `"score":7`)), "outside its levels"},
		{"negative score", decideReply(predicateAnswer, choiceAnswer, swap(scoreAnswer, `"score":1.1`, `"score":-1`)), "outside its levels"},
		{"no choice", decideReply(predicateAnswer, swap(choiceAnswer, `"choice":"shipping",`, ""), scoreAnswer), "no choice"},
		{"boolean choice", decideReply(predicateAnswer, swap(choiceAnswer, `"choice":"shipping"`, `"choice":true`), scoreAnswer), "answer 1"},
		{"choice not offered", decideReply(predicateAnswer, swap(choiceAnswer, `"choice":"shipping"`, `"choice":"legal"`), scoreAnswer), "not offered"},
		{"option not offered", decideReply(predicateAnswer, swap(choiceAnswer, `"value":"billing"`, `"value":"legal"`), scoreAnswer), "not offered"},
		{"boolean option", decideReply(predicateAnswer, swap(choiceAnswer, `"value":"billing"`, `"value":false`), scoreAnswer), "not offered"},
		{"option twice", decideReply(predicateAnswer, swap(choiceAnswer, `"value":"billing"`, `"value":"shipping"`), scoreAnswer), "two probabilities"},
		{"option without a figure", decideReply(predicateAnswer, swap(choiceAnswer, `,"probability":0.1`, ""), scoreAnswer), "without its probability"},
		{"option missing", decideReply(predicateAnswer, swap(choiceAnswer, `,{"value":"billing","probability":0.1}`, ""), scoreAnswer), "1 probabilities for 2"},
		{"no score", decideReply(predicateAnswer, choiceAnswer, swap(scoreAnswer, `"score":1.1,`, "")), "no score"},
		{"level out of range", decideReply(predicateAnswer, choiceAnswer, swap(scoreAnswer, `"value":2`, `"value":3`)), "not offered"},
		{"level under another label", decideReply(predicateAnswer, choiceAnswer, swap(scoreAnswer, `"label":"blocked"`, `"label":"cosmetic"`)), "not offered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := clientOn(t, jsonServer(t, 200, tc.body).URL)
			resp, _, err := c.Decide(context.Background(), decideRequest())
			if !errors.Is(err, ErrResponseShape) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrResponseShape mentioning %q", err, tc.want)
			}
			if resp != nil {
				t.Error("a failed call returned a response")
			}
			if m := c.Stats().Models["gpt-6-luna"]; m.Errors != 1 || m.InputTokens != 2000 || m.CostNanoUSD != 120_000 {
				t.Errorf("stats = %+v, want the billed call accounted", m)
			}
		})
	}
}

func TestDecide_ErrorsAreTyped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		class  error
		api    bool
	}{
		{"bad request", 400, `{"error":{"message":"too many questions","type":"invalid_request_error","param":"questions","code":"invalid_value"}}`, ErrBadRequest, true},
		{"rate limit", 429, `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`, ErrRateLimited, true},
		{"error under a 200", 200, `{"error":{"message":"boom","code":"server_error"}}`, nil, true},
		{"not JSON", 200, `<html>502</html>`, ErrMalformedResponse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := jsonServer(t, tc.status, tc.body, reply{header: map[string]string{litellmCallIDHeader: "call-9"}})
			c, buf := capture(t, Config{BaseURL: srv.URL})
			resp, _, err := c.Decide(context.Background(), decideRequest())
			var apiErr *APIError
			if errors.As(err, &apiErr) != tc.api || resp != nil {
				t.Fatalf("resp %v, err %v", resp, err)
			}
			if tc.class != nil && !errors.Is(err, tc.class) {
				t.Errorf("err = %v, want class %v", err, tc.class)
			}
			if tc.status == 400 && (apiErr.Code != "invalid_value" || apiErr.Param != "questions") {
				t.Errorf("api error = %+v", apiErr)
			}
			wantAll(t, buf.String(), `msg="llmwire call failed"`, "kind=decide", "gateway_call_id=call-9")
			if n := len(srv.requests()); n != 1 {
				t.Errorf("%d requests; a failure is never retried", n)
			}
		})
	}
}

// Every refusal names the problem and opens no socket; a request at the limit
// passes.
func TestDecide_LimitsAreCheckedBeforeSending(t *testing.T) {
	predicates := func(n int) []Question {
		qs := make([]Question, n)
		for i := range qs {
			qs[i] = PredicateQuestion(fmt.Sprintf("q%d", i), "?")
		}
		return qs
	}
	choice := func(n int) []Question {
		opts := make([]Option, n)
		for i := range opts {
			opts[i].Value = fmt.Sprint(i)
		}
		return []Question{ChoiceQuestion("c", "?", opts...)}
	}
	score := func(n int) []Question { return []Question{levelScale(n)} }
	// Two bytes each: the limits count characters.
	long := strings.Repeat("ä", 1048576)
	longInput := strings.Repeat("ä", 10485760)

	srv := jsonServer(t, 500, `{}`)
	c := clientOn(t, srv.URL)
	for _, tc := range []struct {
		name  string
		input string
		qs    []Question
		want  string
	}{
		{"no input", "", predicates(1), "needs an input"},
		{"long input", longInput + "x", predicates(1), "limit of 10485760"},
		{"no questions", "x", nil, "at least one question"},
		{"too many questions", "x", predicates(401), "401 questions are over the limit of 400"},
		{"zero question", "x", []Question{{}}, "question 0: is empty"},
		{"no name", "x", []Question{PredicateQuestion("", "?")}, "no name"},
		{"repeated name", "x", append(predicates(2), PredicateQuestion("q0", "?")), `question 2: repeats the name "q0"`},
		{"no instructions", "x", []Question{PredicateQuestion("a", "")}, "no instructions"},
		{"long instructions", "x", []Question{PredicateQuestion("a", long+"x")}, "limit of 1048576"},
		{"one option", "x", choice(1), "has 1 options; a choice needs at least 2"},
		{"too many options", "x", choice(256), "256 options, over the limit of 255"},
		{"repeated option", "x", []Question{ChoiceQuestion("c", "?", Option{Value: "a"}, Option{Value: "a"})}, `option "a" twice`},
		{"empty option", "x", []Question{ChoiceQuestion("c", "?", Option{Value: "a"}, Option{})}, "option 1 is empty"},
		{"long description", "x", []Question{ChoiceQuestion("c", "?", Option{Value: "a"}, Option{Value: "b", Description: long + "x"})}, "option 1 is over the limit"},
		{"one level", "x", score(1), "has 1 levels; a score needs at least 2"},
		{"too many levels", "x", score(11), "11 levels, over the limit of 10"},
		{"broken input", "a\xff", predicates(1), "input is not valid UTF-8"},
		{"broken name", "x", []Question{PredicateQuestion("a\xff", "?")}, "not valid UTF-8"},
		{"broken instructions", "x", []Question{PredicateQuestion("a", "\xff")}, "not valid UTF-8"},
		{"broken option", "x", []Question{ChoiceQuestion("c", "?", Option{Value: "a"}, Option{Value: "\xff"})}, "option 1 is not valid UTF-8"},
		{"broken level description", "x", []Question{ScoreQuestion("s", "?", Level{Label: "a", Description: "\xff"}, Level{Label: "b"})}, "level 0 is not valid UTF-8"},
		{"empty label", "x", []Question{ScoreQuestion("s", "?", Level{Label: "a"}, Level{})}, "level 1 is empty"},
	} {
		_, _, err := c.Decide(context.Background(), DecideRequest{Model: "gpt-6-luna", Input: tc.input, Questions: tc.qs})
		var unsup *UnsupportedError
		if !errors.As(err, &unsup) || unsup.Demotable || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a refusal mentioning %q", tc.name, err, tc.want)
		}
	}
	if n := len(srv.requests()); n != 0 {
		t.Errorf("%d refused requests reached the network", n)
	}

	for name, req := range map[string]DecideRequest{
		"input":        {Input: longInput, Questions: predicates(1)},
		"instructions": {Input: "x", Questions: []Question{PredicateQuestion("a", long)}},
		"questions":    {Input: "x", Questions: predicates(400)},
		"options":      {Input: "x", Questions: choice(255)},
		"levels":       {Input: "x", Questions: score(10)},
	} {
		req.Model = "gpt-6-luna"
		if _, err := c.planDecide(req); err != nil {
			t.Errorf("%s at the limit: %v", name, err)
		}
	}
}

// Each call method takes its own kind of model only.
func TestDecide_ModelAndMethodMustMatch(t *testing.T) {
	c := testClient(t, nil)
	var unsup *UnsupportedError
	for _, model := range []string{"gpt-6.2-sol", "text-embedding-3-small"} {
		req := decideRequest()
		req.Model = model
		if _, _, err := c.Decide(context.Background(), req); !errors.As(err, &unsup) || unsup.Feature != "decisions" {
			t.Errorf("Decide on %s: %v", model, err)
		}
	}
	var unknown *UnknownModelError
	if _, _, err := c.Decide(context.Background(), DecideRequest{Model: "nope"}); !errors.As(err, &unknown) {
		t.Errorf("unknown model: %v", err)
	}
	if _, err := c.Validate(ChatRequest{Model: "gpt-6-luna", Messages: []Message{User("hi")}}); !errors.As(err, &unsup) || unsup.Feature != "chat" {
		t.Errorf("chat on a decisions model: %v", err)
	}
	if _, _, err := c.Embed(context.Background(), EmbedRequest{Model: "gpt-6-luna", Inputs: []string{"x"}}); !errors.As(err, &unsup) || unsup.Feature != "embeddings" {
		t.Errorf("embed on a decisions model: %v", err)
	}
}

// The caller's cancellation ends a call that is under way, under its own name.
func TestDecide_HonoursTheCallerContext(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(arrived)
		<-release
	}))
	defer srv.Close()
	defer close(release)

	// The guard ends in DeadlineExceeded, which is not what is asserted.
	guard, stop := context.WithTimeout(context.Background(), hangGuard)
	defer stop()
	ctx, cancel := context.WithCancel(guard)
	defer cancel()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()
	c := clientOn(t, srv.URL)
	if _, _, err := c.Decide(ctx, decideRequest()); !errors.Is(err, context.Canceled) || errors.Is(err, ErrCallCap) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if m := c.Stats().Models["gpt-6-luna"]; m.Errors != 1 {
		t.Errorf("stats = %+v, want the call counted as failed", m)
	}
}

// Counts and figures on the line, never a text: not the input, not a question,
// not an answer, on success and on a mismatch alike.
func TestDecide_LogsNoText(t *testing.T) {
	for body, want := range map[string]string{
		decideReply(predicateAnswer, choiceAnswer, scoreAnswer): `level=DEBUG msg="llmwire call"`,
		decideReply(predicateAnswer, scoreAnswer, choiceAnswer): `msg="llmwire call failed"`,
	} {
		c, buf := capture(t, Config{BaseURL: jsonServer(t, 200, body).URL})
		_, _, _ = c.Decide(context.Background(), decideRequest())
		got := buf.String()
		if strings.Count(got, "\n") != 1 {
			t.Fatalf("want one line, got:\n%s", got)
		}
		wantAll(t, got, want, "kind=decide", "questions=3", "input_tokens=2000", "cost_usd=0.000120")
		for _, leak := range []string{"secret-input", "damaged", "severity", "shipping", "blocked"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q reached the log: %s", leak, got)
			}
		}
	}
}

// A decisions lane beside lanes on other hosts: its request goes to its own
// host with its own key, and a model nobody configured goes nowhere.
func TestFromEnvModels_RoutesDecide(t *testing.T) {
	srvA := jsonServer(t, 200, goodCompletion)
	srvB := jsonServer(t, 200, `{"model":"md","answers":[{"type":"predicate","name":"p","probability":0}],"usage":{"input_tokens":1,"output_tokens":0}}`)
	reg := registryFrom(t, multiDoc+`  - id: md
    endpoint: decisions
    wire_api: decisions
    provider: b
`)
	c, err := FromEnvModels(Config{Registry: reg, Lookup: mapLookup(map[string]string{
		"LLMWIRE_A_BASE_URL": srvA.URL, "LLMWIRE_A_API_KEY": "ka",
		"LLMWIRE_B_BASE_URL": srvB.URL, "LLMWIRE_B_API_KEY": "kb",
	})}, "ma1", "md")
	if err != nil {
		t.Fatal(err)
	}
	ask := DecideRequest{Model: "md", Input: "x", Questions: []Question{PredicateQuestion("p", "?")}}
	resp, warnings, err := c.Decide(context.Background(), ask)
	if err != nil {
		t.Fatal(err)
	}
	// A reported 0 is an answer; a model with no rate is unknown, not free.
	if p := resp.Answers[0].Probability; p == nil || *p != 0 {
		t.Errorf("probability = %v, want a reported 0", p)
	}
	if resp.Usage.Cost.Provenance != Unpriced || len(warnings) != 1 {
		t.Errorf("cost %+v, warnings %v", resp.Usage.Cost, warnings)
	}
	if r := srvB.last(); r == nil || r.URL.Path != "/decisions" || r.Header.Get("Authorization") != "Bearer kb" {
		t.Errorf("host b got %+v", r)
	}
	if len(srvA.requests()) != 0 {
		t.Error("the decisions request reached the chat host")
	}
	if c.Stats().Models["md"].Calls != 1 {
		t.Errorf("stats = %+v", c.Stats())
	}
	ask.Model = "mb"
	var notConfigured *ModelNotConfiguredError
	if _, _, err := c.Decide(context.Background(), ask); !errors.As(err, &notConfigured) {
		t.Errorf("unlisted model: %v", err)
	}
}

// Direct, the vendor's key alone is enough; behind the gateway the alias goes
// out, and the price is the proxy's or nothing.
func TestFromEnv_Decide(t *testing.T) {
	if _, err := FromEnv("gpt-6-luna", Config{Lookup: mapLookup(map[string]string{"LLMWIRE_OPENAI_API_KEY": "k"})}); err != nil {
		t.Fatalf("direct: %v", err)
	}
	srv := jsonServer(t, 200, decideReply(predicateAnswer, choiceAnswer, scoreAnswer), reply{header: map[string]string{
		litellmCostHeader: "0.0002", litellmCostInputHeader: "0.0002", litellmCallIDHeader: "call-7", litellmCostDiscountHeader: "0.0001",
	}})
	c, err := FromEnv("gpt-6-luna", Config{Lookup: mapLookup(gatewayEnv(srv.URL, "gpt-6-luna=gw-luna"))})
	if err != nil {
		t.Fatal(err)
	}
	resp, warnings, err := c.Decide(context.Background(), decideRequest())
	if err != nil {
		t.Fatal(err)
	}
	var sent struct{ Model string }
	if err := json.Unmarshal(srv.lastBody(), &sent); err != nil || sent.Model != "gw-luna" {
		t.Errorf("sent model %q, %v", sent.Model, err)
	}
	if c := resp.Usage.Cost; c.Provenance != Reported || c.NanoUSD != 200_000 {
		t.Errorf("cost = %+v", c)
	}
	if v := resp.Gateway.Cost.InputNanoUSD; resp.Gateway.CallID != "call-7" || v == nil || *v != 200_000 {
		t.Errorf("gateway = %+v", resp.Gateway)
	}
	if len(warnings) != 1 || warnings[0].Feature != "gateway_cost" {
		t.Errorf("warnings = %v, want the operator's discount named", warnings)
	}
}

func TestProfile_DecisionsValidation(t *testing.T) {
	const ok = "profiles:\n  - id: d\n    endpoint: decisions\n    wire_api: decisions\n"
	// The limits are the vendor's to state: without one, the endpoint decides.
	reg := registryFrom(t, ok)
	if _, err := testClient(t, reg).planDecide(DecideRequest{Model: "d", Input: "x",
		Questions: []Question{levelScale(11)}}); err != nil {
		t.Errorf("no stated limit: %v", err)
	}
	for name, doc := range map[string]string{
		"no protocol":        strings.Replace(ok, "    wire_api: decisions\n", "", 1),
		"chat protocol":      strings.Replace(ok, "wire_api: decisions", "wire_api: responses", 1),
		"negative limit":     ok + "    decision: {max_levels: -1}\n",
		"vision":             ok + "    vision: true\n",
		"streaming":          ok + "    streaming: {supported: true}\n",
		"reasoning":          ok + "    reasoning: {supported: true}\n",
		"output cap":         ok + "    max_tokens_param: max_tokens\n",
		"embedding":          ok + "    embedding: {default_dimensions: 8}\n",
		"limits on a chat":   chatHead + "    decision: {max_levels: 10}\n",
		"protocol on a chat": chatHead + "    wire_api: decisions\n",
		"on an embeddings":   embedHead + "    decision: {max_levels: 10}\n",
	} {
		if _, err := NewRegistry([]byte(doc)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if err := validateBaseURL("https://gw.example/v1/decisions", false); err == nil {
		t.Error("a base URL ending in /decisions was accepted")
	}
}

// levelScale is a score question with n levels.
func levelScale(n int) Question {
	levels := make([]Level, n)
	for i := range levels {
		levels[i].Label = fmt.Sprint(i)
	}
	return ScoreQuestion("s", "?", levels...)
}
