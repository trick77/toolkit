package llmwire

import "testing"

// These tests pin the coerced request plan produces, not the warning text.

func mustPlan(t *testing.T, c *Client, req ChatRequest, stream bool) *wirePlan {
	t.Helper()
	pl, _, err := c.plan(req, stream)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return pl
}

// Every BestEffort demotion has to leave the coerced request without the thing
// that was refused. A refusal that warned and then sent the knob anyway would
// turn a caught error into the 400 this package exists to prevent.
func TestPlan_BestEffortDropsWhatItRefused(t *testing.T) {
	c := testClient(t, Default())

	t.Run("effort outside the accepted set", func(t *testing.T) {
		pl := mustPlan(t, c, ChatRequest{
			Model:      "glm-5.3-flash",
			Messages:   []Message{User("hi")},
			Reasoning:  ReasoningEffort("medium"),
			BestEffort: true,
		}, false)
		if pl.req.Reasoning != nil {
			t.Error("the refused effort survived into the plan")
		}
	})

	t.Run("image on a text-only model keeps the text", func(t *testing.T) {
		req := ChatRequest{
			Model: "textonly",
			Messages: []Message{{
				Role: RoleUser,
				Parts: []Part{
					{Kind: PartText, Text: "what is this"},
					{Kind: PartImage, URL: "data:image/png;base64,AAAA"},
				},
			}},
			BestEffort: true,
		}
		pl := mustPlan(t, testClient(t, registryFrom(t, textOnlyDoc)), req, false)
		parts := pl.req.Messages[0].Parts
		if len(parts) != 1 || parts[0].Kind != PartText {
			t.Fatalf("parts = %+v, want the text part only", parts)
		}
		// The caller's own slice is untouched: Validate is documented as
		// network-free and read-only, and it is exported.
		if len(req.Messages[0].Parts) != 2 {
			t.Error("planning mutated the caller's message")
		}
	})

	t.Run("tools on a model without them", func(t *testing.T) {
		reg := registryFrom(t, `profiles:
  - id: plain
    wire_model_id: plain
    max_tokens_param: max_tokens
    verified: measured
    streaming: {supported: true, accepts_stream_options: true}
`)
		pl := mustPlan(t, testClient(t, reg), ChatRequest{
			Model:      "plain",
			Messages:   []Message{User("hi")},
			Tools:      []Tool{{Name: "search"}},
			ToolChoice: ToolChoice{Mode: ToolChoiceAuto},
			BestEffort: true,
		}, false)
		if pl.req.Tools != nil || pl.req.ToolChoice.Mode != ToolChoiceUnset {
			t.Errorf("tools=%v choice=%v, want both dropped", pl.req.Tools, pl.req.ToolChoice)
		}
	})
}

// The tier-3 coercions are recorded on the request too, so the renderer emits
// what was decided rather than deciding again.
func TestPlan_Tier3CoercionsAreRecorded(t *testing.T) {
	reg := registryFrom(t, `profiles:
  - id: jsonobj
    wire_model_id: jsonobj
    max_tokens_param: max_tokens
    verified: measured
    tools:
      supported: true
      format: native
      tool_choice_values: [auto]
    streaming: {supported: true, accepts_stream_options: true}
`)
	c := testClient(t, reg)

	pl := mustPlan(t, c, ChatRequest{
		Model:      "jsonobj",
		Messages:   []Message{User("hi")},
		Tools:      []Tool{{Name: "search"}},
		ToolChoice: ToolChoice{Mode: ToolChoiceRequired},
	}, false)
	if pl.req.ToolChoice.Mode != ToolChoiceAuto {
		t.Errorf("tool choice = %q, want the recorded relaxation to %q",
			pl.req.ToolChoice.Mode, ToolChoiceAuto)
	}

	pl = mustPlan(t, c, ChatRequest{
		Model:      "jsonobj",
		Messages:   []Message{User("hi")},
		ToolChoice: ToolChoice{Mode: ToolChoiceAuto},
	}, false)
	if pl.req.ToolChoice.Mode != ToolChoiceUnset {
		t.Error("a tool choice with no tools survived into the plan")
	}
}

// Whether the caller's temperature is inert depends on whether the request will
// actually reason, which BestEffort can change after the fact: a demoted
// ReasoningOff leaves a thinking model, so the warning must still fire.
func TestPlan_InertSamplingWarnsAfterADemotedReasoningOff(t *testing.T) {
	reg := registryFrom(t, `profiles:
  - id: always
    wire_model_id: always
    max_tokens_param: max_tokens
    verified: measured
    reasoning:
      supported: true
      enabled_by_default: true
      can_be_disabled: false
      control: effort
      effort_values: [low, high]
    temperature: {supported: true, inert_while_reasoning: true}
    streaming: {supported: true, accepts_stream_options: true}
`)
	_, warnings, err := testClient(t, reg).plan(ChatRequest{
		Model:       "always",
		Messages:    []Message{User("hi")},
		Reasoning:   ReasoningOff(),
		Temperature: f64(0.2),
		BestEffort:  true,
	}, false)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var sawInert bool
	for _, w := range warnings {
		if w.Feature == "temperature" {
			sawInert = true
		}
	}
	if !sawInert {
		t.Errorf("a demoted reasoning-off left the model thinking, so temperature is inert; "+
			"warnings = %v", warnings)
	}
}

// Not a streaming call: there is no usage chunk to ask for. The streaming cases
// are TestRender_StreamKeys.
func TestPlan_NonStreamingCallAsksForNoUsageChunk(t *testing.T) {
	c := testClient(t, registryFrom(t, chatHead+
		"    streaming: {supported: true, needs_include_usage: true, accepts_stream_options: true}\n"))
	if mustPlan(t, c, ChatRequest{Model: "m", Messages: []Message{User("hi")}}, false).includeUsage {
		t.Error("include_usage set on a non-streaming call")
	}
}

// A cap above the model's output limit is a warning, not a refusal: every
// endpoint measured clamps silently, so the call works and only the caller's
// expectation is wrong.
func TestPlan_CapAboveTheModelLimitWarns(t *testing.T) {
	huge := 1 << 20
	pl, warnings, err := testClient(t, Default()).plan(ChatRequest{
		Model:     "glm-5.3-flash",
		Messages:  []Message{User("hi")},
		MaxTokens: &huge,
	}, false)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var saw bool
	for _, w := range warnings {
		if w.Feature == "max_tokens" {
			saw = true
		}
	}
	if !saw {
		t.Errorf("no warning for a cap above the model's limit: %v", warnings)
	}
	// Still sent verbatim: rewriting it would hide the profile's limit behind a
	// number the caller never chose.
	if pl.req.MaxTokens == nil || *pl.req.MaxTokens != huge {
		t.Errorf("MaxTokens = %v, want it passed through", pl.req.MaxTokens)
	}
}
