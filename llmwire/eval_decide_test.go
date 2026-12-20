package llmwire

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Probes for the decisions models. Both passed on 2026-12-18 for gpt-6-luna
// against api.openai.com, 3 calls (FINDINGS.md). No refusal came back and no
// limit was tried. microsoft-decision-1.1 has not run.

var decideModels = []string{"gpt-6-luna", "microsoft-decision-1.1"}

// eachDecideModel runs probe per model; one without a key is skipped.
func eachDecideModel(t *testing.T, probe func(t *testing.T, model string)) {
	for _, model := range decideModels {
		t.Run(model, func(t *testing.T) { probe(t, model) })
	}
}

// decideProbe is one metered typed call through FromEnv: the vendor host with
// its key, or the gateway when LLMWIRE_LITELLM_MODELS lists the model or only
// the gateway serves it.
func decideProbe(t *testing.T, decideModel string, req DecideRequest) (*DecideResponse, []Warning, error) {
	t.Helper()
	evalGate(t)
	c, err := FromEnv(decideModel, Config{CallTimeout: time.Minute})
	if err != nil {
		t.Skipf("live probe: %v", err)
	}
	req.Model = decideModel
	theMeter.reserve(t, decideModel)
	resp, warnings, err := c.Decide(context.Background(), req)
	if resp != nil {
		theMeter.record(decideModel, resp.Usage)
	}
	return resp, warnings, err
}

// TestProbe_DecideEveryKind: one question of each kind with an obvious answer.
// Decide itself holds the reply against the documented shape (names echoed,
// order kept, one probability per option, level indexes from 0), so a pass
// measures all of it.
func TestProbe_DecideEveryKind(t *testing.T) { eachDecideModel(t, probeDecideEveryKind) }

func probeDecideEveryKind(t *testing.T, model string) {
	resp, warnings, err := decideProbe(t, model, DecideRequest{
		Input: "The package arrived with a broken screen and the phone does not turn on.",
		Questions: []Question{
			PredicateQuestion("damaged", "Does the customer report a damaged item?"),
			PredicateQuestion("refund_paid", "Does the customer say a refund has already been paid?"),
			ChoiceQuestion("topic", "What is the message about?",
				Option{Value: "product", Description: "A problem with the item itself."},
				Option{Value: "billing", Description: "Invoices and payments."}),
			ScoreQuestion("severity", "How severe is the defect?",
				Level{Label: "Cosmetic", Description: "Looks only."},
				Level{Label: "Degraded", Description: "Works in part."},
				Level{Label: "Unusable", Description: "Does not work at all."}),
		},
	})
	if err != nil {
		t.Fatalf("FINDING REJECTED: %v", err)
	}
	t.Logf("model %q, timing %+v, warnings %v", resp.Model, resp.Timing, warnings)
	t.Logf("FINDING usage raw %s; cost %+v", resp.Usage.Raw, resp.Usage.Cost)
	for _, a := range resp.Answers {
		if a.Refused {
			t.Errorf("FINDING REFUSED: %s", a.Name)
			continue
		}
		switch a.Kind {
		case QuestionPredicate:
			t.Logf("%s: probability %g", a.Name, *a.Probability)
		case QuestionChoice:
			t.Logf("%s: %s %+v, confidence reported %v", a.Name, a.Choice, a.Options, a.Confidence != nil)
		case QuestionScore:
			var mean float64
			for i, l := range a.Levels {
				mean += float64(i) * l.Probability
			}
			t.Logf("%s: score %g against a weighted mean of %g, %+v, confidence reported %v", a.Name, *a.Score, mean, a.Levels, a.Confidence != nil)
		}
	}
	if a := resp.Answers; !a[0].Refused && !a[1].Refused && *a[0].Probability <= *a[1].Probability {
		t.Errorf("FINDING: the stated defect (%g) is no likelier than the unmentioned refund (%g)",
			*a[0].Probability, *a[1].Probability)
	}
}

// TestProbe_DecideCacheContainment: the guide says cached and written tokens
// sit inside input_tokens. The same long input twice; a figure beside the total
// would be priced wrong.
func TestProbe_DecideCacheContainment(t *testing.T) { eachDecideModel(t, probeDecideCacheContainment) }

func probeDecideCacheContainment(t *testing.T, model string) {
	req := DecideRequest{
		Input:     strings.Repeat("The quick brown fox jumps over the lazy dog near the riverbank at dawn. ", 400),
		Questions: []Question{PredicateQuestion("fox", "Does the text mention a fox?")},
	}
	for call := 1; call <= 2; call++ {
		resp, _, err := decideProbe(t, model, req)
		if err != nil {
			t.Fatalf("FINDING call %d REJECTED: %v", call, err)
		}
		in := resp.Usage.Input
		t.Logf("call %d: raw %s; nocache %d; cost %+v", call, resp.Usage.Raw, Tokens(in.NoCache), resp.Usage.Cost)
		if Tokens(in.CacheRead)+Tokens(in.CacheWrite) > Tokens(in.Total) {
			t.Errorf("FINDING BESIDE: read %d plus write %d above input_tokens %d",
				Tokens(in.CacheRead), Tokens(in.CacheWrite), Tokens(in.Total))
		}
	}
}
