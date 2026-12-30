package llmwire

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A role check at boot: "the vision lane needs a model that takes images" fails
// with the model, what it lacks and what would do, before the first request.

func TestRegistry_Require(t *testing.T) {
	reg := Default()

	p, err := reg.Require("mimo-v2.6-flash", Needs{Tools: true, Vision: true, JSONObject: true})
	if err != nil || p.ID != "mimo-v2.6-flash" {
		t.Fatalf("got %v, %v", p, err)
	}

	// No shipped chat model is text-only since mimo-v2.5-pro retired.
	_, err = registryFrom(t, textOnlyDoc).Require("textonly", Needs{Vision: true, Tools: true})
	var ce *CapabilityError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *CapabilityError", err)
	}
	if ce.Model != "textonly" || !slices.Equal(ce.Missing, []string{"vision"}) {
		t.Errorf("error = %+v", ce)
	}
	if !slices.Contains(ce.Satisfying, "seeing") || slices.Contains(ce.Satisfying, "textonly") {
		t.Errorf("satisfying = %v", ce.Satisfying)
	}
	for _, want := range []string{`"textonly"`, "vision", "seeing"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q does not name %s", err, want)
		}
	}

	// An embeddings model has no chat role to play.
	if _, err := reg.Require("text-embedding-3-small", Needs{}); err == nil || !strings.Contains(err.Error(), "chat") {
		t.Errorf("embeddings model: err = %v", err)
	}
	var unknown *UnknownModelError
	if _, err := reg.Require("nope", Needs{}); !errors.As(err, &unknown) {
		t.Errorf("unknown model: err = %v", err)
	}
}

func TestRegistry_RequireDecision(t *testing.T) {
	reg := Default()
	if p, err := reg.RequireDecision("gpt-6-luna"); err != nil || p.ID != "gpt-6-luna" {
		t.Fatalf("got %v, %v", p, err)
	}
	for _, id := range []string{"glm-5.3-flash", "text-embedding-3-small"} {
		_, err := reg.RequireDecision(id)
		if err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "gpt-6-luna") {
			t.Errorf("%s: err = %v, want one naming the model and the valid choices", id, err)
		}
	}
	var unknown *UnknownModelError
	if _, err := reg.RequireDecision("nope"); !errors.As(err, &unknown) {
		t.Errorf("unknown model: err = %v", err)
	}
	if got, want := reg.DecisionModels(), []string{"gpt-6-luna", "microsoft-decision-1.1"}; !slices.Equal(got, want) {
		t.Errorf("DecisionModels = %v, want %v", got, want)
	}
}

func TestRegistry_ChatModels(t *testing.T) {
	reg := Default()
	all := reg.ChatModels(Needs{})
	if slices.Contains(all, "text-embedding-3-small") || !slices.Contains(all, "glm-5.3-flash") {
		t.Errorf("ChatModels = %v", all)
	}
	if !slices.IsSorted(all) {
		t.Errorf("not sorted: %v", all)
	}
	vision := registryFrom(t, textOnlyDoc).ChatModels(Needs{Vision: true})
	if !slices.Equal(vision, []string{"seeing"}) {
		t.Errorf("only the vision profile qualifies: %v", vision)
	}

	strict := registryFrom(t, chatHead)
	for _, n := range []Needs{{Tools: true}, {Vision: true}, {JSONObject: true}, {JSONSchema: true}, {Streaming: true}} {
		if got := strict.ChatModels(n); len(got) != 0 {
			t.Errorf("%+v: a bare profile satisfies it: %v", n, got)
		}
	}
}
