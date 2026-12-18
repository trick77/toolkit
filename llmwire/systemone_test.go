package llmwire

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func systemOneRequest() DecideRequest {
	req := decideRequest()
	req.Model = "microsoft-decision-1.1"
	return req
}

// The three answers to systemOneRequest.
const (
	noulReply       = `"damaged":{"type":"noul","noul":0.95}`
	choiceReply     = `"team":{"type":"choice","choice":"shipping","confidence":0.8,"probabilities":{"shipping":0.9,"billing":0.1}}`
	scoreReply      = `"severity":{"type":"score","score":1.1,"confidence":0.55,"legend":{"0":"cosmetic: Looks only.","1":"degraded","2":"blocked"},"probabilities":{"2":0.2,"0":0.1,"1":0.7}}`
	systemOneTokens = `{"input_tokens":62,"output_tokens":3}`
)

func systemOneBody(answers ...string) string {
	return `{"model":"microsoft-decision-1.1","answers":{` + strings.Join(answers, ",") + `},"usage":` + systemOneTokens + `}`
}

// systemOneOn is a client whose gateway answers with body.
func systemOneOn(t *testing.T, body string) (*Client, *testServer) {
	t.Helper()
	srv := jsonServer(t, 200, body, reply{header: map[string]string{litellmCostHeader: "2.604e-06"}})
	c, err := FromEnv("microsoft-decision-1.1", Config{Lookup: mapLookup(gatewayEnv(srv.URL+"/v1", "microsoft-decision-1.1=gw-decision"))})
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

// Questions, options and levels keep the caller's order on the wire, where a
// map would sort them: "severity" goes last, "billing" before "shipping".
func TestSystemOne_RendersEveryKind(t *testing.T) {
	c, srv := systemOneOn(t, systemOneBody(noulReply, choiceReply, scoreReply))
	if _, _, err := c.Decide(context.Background(), systemOneRequest()); err != nil {
		t.Fatal(err)
	}
	if r := srv.last(); r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" {
		t.Errorf("sent %s %s", r.Method, r.URL.Path)
	}
	want := `{"model":"gw-decision","questions":{` +
		`"damaged":{"instructions":"Is the item damaged?","type":"noul"},` +
		`"team":{"criteria":{"billing":"Invoices.","shipping":"shipping"},"instructions":"Which team?","type":"choice"},` +
		`"severity":{"criteria":["cosmetic: Looks only.","degraded","blocked"],"instructions":"How severe?","type":"score"}},` +
		`"state":"secret-input"}`
	if got := string(srv.lastBody()); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}

	req := systemOneRequest()
	req.Questions = []Question{ChoiceQuestion("team", "Which?", Option{Value: "z"}, Option{Value: "a"})}
	_, _, _ = c.Decide(context.Background(), req)
	if got := string(srv.lastBody()); !strings.Contains(got, `{"z":"z","a":"a"}`) {
		t.Errorf("options were reordered: %s", got)
	}
}

// The caller reads the same Answers as over /decisions, whatever the order of
// the reply.
func TestSystemOne_ReadsEveryKind(t *testing.T) {
	const legend = `{"0":"cosmetic: Looks only.","1":"degraded","2":"blocked"}`
	if !strings.Contains(scoreReply, legend) {
		t.Fatal("the legend is not in the reply")
	}
	withLegend := func(other string) string { return strings.Replace(scoreReply, legend, other, 1) }
	want := []Answer{
		{Name: "damaged", Kind: QuestionPredicate, Probability: ptr(0.95)},
		{Name: "team", Kind: QuestionChoice, Choice: "shipping", Confidence: ptr(0.8),
			Options: []OptionProbability{{"billing", 0.1}, {"shipping", 0.9}}},
		{Name: "severity", Kind: QuestionScore, Score: ptr(1.1), Confidence: ptr(0.55),
			Levels: []LevelProbability{{"cosmetic", 0.1}, {"degraded", 0.7}, {"blocked", 0.2}}},
	}
	for name, score := range map[string]string{
		"legend": scoreReply, "null": withLegend("null"), "a list": withLegend(`["cosmetic"]`),
		"of objects": withLegend(`{"0":{"label":"cosmetic"},"1":null}`),
	} {
		c, _ := systemOneOn(t, systemOneBody(score, choiceReply, noulReply))
		resp, warnings, err := c.Decide(context.Background(), systemOneRequest())
		if err != nil || len(warnings) != 0 {
			t.Fatalf("%s: %v, warnings %v", name, err, warnings)
		}
		if !reflect.DeepEqual(resp.Answers, want) {
			t.Errorf("%s: answers = %+v", name, resp.Answers)
		}
		if resp.Model != "microsoft-decision-1.1" || Tokens(resp.Usage.Input.Total) != 62 {
			t.Errorf("%s: model %q, usage %+v", name, resp.Model, resp.Usage)
		}
		if cost := resp.Usage.Cost; cost.Provenance != Reported || cost.NanoUSD != 2604 {
			t.Errorf("%s: cost = %+v", name, cost)
		}
	}
}

// A refusal under its question's name is one; a reported 0 is an answer.
func TestSystemOne_RefusalAndZero(t *testing.T) {
	c, _ := systemOneOn(t, systemOneBody(`"damaged":{"type":"noul","noul":0}`, `"team":{"type":"refusal"}`, scoreReply))
	resp, _, err := c.Decide(context.Background(), systemOneRequest())
	if err != nil {
		t.Fatal(err)
	}
	if p := resp.Answers[0].Probability; p == nil || *p != 0 {
		t.Errorf("probability = %v, want a reported 0", p)
	}
	if want := (Answer{Name: "team", Kind: QuestionChoice, Refused: true}); !reflect.DeepEqual(resp.Answers[1], want) {
		t.Errorf("refused answer = %+v", resp.Answers[1])
	}
}

func TestSystemOne_MismatchedAnswersAreRefused(t *testing.T) {
	swap := func(answer, old, repl string) string {
		t.Helper()
		out := strings.Replace(answer, old, repl, 1)
		if out == answer {
			t.Fatalf("%q is not in %s", old, answer)
		}
		return out
	}
	for name, answers := range map[string][]string{
		"none":                    {},
		"one missing":             {noulReply, choiceReply},
		"one too many":            {noulReply, choiceReply, scoreReply, `"other":{"type":"noul","noul":1}`},
		"another name":            {swap(noulReply, "damaged", "broken"), choiceReply, scoreReply},
		"another kind":            {`"damaged":{"type":"score","score":1}`, choiceReply, scoreReply},
		"no probability":          {`"damaged":{"type":"noul"}`, choiceReply, scoreReply},
		"not an object":           {`"damaged":0.95`, choiceReply, scoreReply},
		"option not offered":      {noulReply, swap(choiceReply, `"billing":0.1`, `"sales":0.1`), scoreReply},
		"option missing":          {noulReply, swap(choiceReply, `,"billing":0.1`, ""), scoreReply},
		"option without figure":   {noulReply, swap(choiceReply, `"billing":0.1`, `"billing":null`), scoreReply},
		"levels by name":          {noulReply, choiceReply, swap(scoreReply, `"2":0.2`, `"blocked":0.2`)},
		"level out of range":      {noulReply, choiceReply, swap(scoreReply, `"2":0.2`, `"3":0.2`)},
		"legend in another order": {noulReply, choiceReply, swap(scoreReply, `"1":"degraded","2":"blocked"`, `"1":"blocked","2":"degraded"`)},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := systemOneOn(t, systemOneBody(answers...))
			resp, _, err := c.Decide(context.Background(), systemOneRequest())
			if !errors.Is(err, ErrResponseShape) || resp != nil {
				t.Fatalf("got %+v, %v", resp, err)
			}
			for _, text := range []string{"damaged", "shipping", "degraded", "secret"} {
				if strings.Contains(err.Error(), text) {
					t.Errorf("the error carries a text: %v", err)
				}
			}
			if m := c.Stats().Models["microsoft-decision-1.1"]; m.Errors != 1 || m.InputTokens != 62 {
				t.Errorf("stats = %+v", m)
			}
		})
	}
}

// Straight to Foundry: the resource's own host is required, and no rate is
// known, so the call is unpriced and not free.
func TestSystemOne_Direct(t *testing.T) {
	env := map[string]string{"LLMWIRE_MICROSOFT_API_KEY": "k"}
	if _, err := FromEnv("microsoft-decision-1.1", Config{Lookup: mapLookup(env)}); err == nil {
		t.Error("no base URL was accepted")
	}
	srv := jsonServer(t, 200, systemOneBody(noulReply, choiceReply, scoreReply))
	env["LLMWIRE_MICROSOFT_BASE_URL"] = srv.URL + "/providers/microsoft/v1"
	c, err := FromEnv("microsoft-decision-1.1", Config{Lookup: mapLookup(env)})
	if err != nil {
		t.Fatal(err)
	}
	resp, _, err := c.Decide(context.Background(), systemOneRequest())
	if err != nil {
		t.Fatal(err)
	}
	if r := srv.last(); r.URL.Path != "/providers/microsoft/v1/systemone" || r.Header.Get("api-key") != "k" || r.Header.Get("Authorization") != "" {
		t.Errorf("sent to %s with %v", r.URL.Path, r.Header)
	}
	var sent struct{ Model string }
	if err := json.Unmarshal(srv.lastBody(), &sent); err != nil || sent.Model != "microsoft-decision-1.1" {
		t.Errorf("sent model %q, %v", sent.Model, err)
	}
	if resp.Usage.Cost.Provenance != Unpriced {
		t.Errorf("cost = %+v", resp.Usage.Cost)
	}
	if err := validateBaseURL("https://gw.example/v1/systemone", false); err == nil {
		t.Error("a base URL ending in /systemone was accepted")
	}
}
