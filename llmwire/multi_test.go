package llmwire

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// One client, several models on several hosts: each request goes to its own
// model's host with its own provider's key, so a lane swap is a config change.

const multiDoc = `providers:
  a: {emulate_opencode: true}
  b: {}
profiles:
  - id: ma1
    wire_model_id: ma1
    provider: a
    max_tokens_param: max_tokens
    streaming: {supported: true, accepts_stream_options: true}
  - id: ma2
    wire_model_id: ma2
    provider: a
    max_tokens_param: max_tokens
  - id: mb
    wire_model_id: mb
    provider: b
    max_tokens_param: max_tokens
  - id: other
    wire_model_id: other
    provider: b
    max_tokens_param: max_tokens
`

// recordingServer answers every chat request with goodCompletion, or hiStream when
// asked to stream.
func recordingServer(t *testing.T) *testServer {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			sseHandler(hiStream, reply{})(w, r)
			return
		}
		reply{}.preamble(w, "application/json", http.StatusOK)
		_, _ = w.Write([]byte(goodCompletion))
	})
}

func TestFromEnvModels_RoutesEachModelToItsProvider(t *testing.T) {
	srvA, srvB := recordingServer(t), recordingServer(t)
	reg := registryFrom(t, multiDoc)
	c, err := FromEnvModels(Config{Registry: reg, Lookup: mapLookup(map[string]string{
		"LLMWIRE_A_BASE_URL": srvA.URL, "LLMWIRE_A_API_KEY": "ka",
		"LLMWIRE_B_BASE_URL": srvB.URL, "LLMWIRE_B_API_KEY": "kb",
	})}, "ma1", "ma2", "mb")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, m := range []string{"ma1", "mb", "ma2"} {
		if _, _, err := c.Chat(ctx, ChatRequest{Model: m, Messages: []Message{User("hi")}}); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
	s, _, err := c.ChatStream(ctx, ChatRequest{Model: "ma1", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Collect(nil); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	a, b := srvA.requests(), srvB.requests()
	if len(a) != 3 || len(b) != 1 {
		t.Fatalf("host a saw %d calls, b saw %d; want 3 and 1", len(a), len(b))
	}
	session := a[0].Header.Get(HeaderSessionID)
	for _, r := range a {
		if auth := r.Header.Get("Authorization"); auth != "Bearer ka" {
			t.Errorf("host a got %q", auth)
		}
		// One opencode identity per provider: every call to a shares it.
		if got := r.Header.Get(HeaderSessionID); got == "" || got != session {
			t.Errorf("host a session %q, want one id for the provider (%q)", got, session)
		}
	}
	if h := b[0].Header; h.Get("Authorization") != "Bearer kb" || h.Get(HeaderSessionID) != "" {
		t.Errorf("host b got %v; its provider does not emulate opencode", h)
	}

	// One client, one set of counters, whichever host ran the call.
	st := c.Stats()
	if st.Models["ma1"].Calls != 2 || st.Models["mb"].Calls != 1 {
		t.Errorf("stats = %+v", st.Models)
	}
}

// A line named without its version and the version it stands for are one
// model: a client built with either takes requests naming the other.
func TestFromEnvModels_LineAndItsVersionAreOneModel(t *testing.T) {
	for built, asked := range map[string]string{"claude-opus": "claude-opus-5-6", "claude-opus-5-6": "claude-opus"} {
		c, err := FromEnvModels(Config{Lookup: mapLookup(map[string]string{"LLMWIRE_ANTHROPIC_API_KEY": "k"})}, built)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Validate(ChatRequest{Model: asked, Messages: []Message{User("hi")}}); err != nil {
			t.Errorf("built with %s, asked %s: %v", built, asked, err)
		}
		if sub, err := c.ForModel(asked); err != nil || sub == nil {
			t.Errorf("built with %s, ForModel(%s): %v, %v", built, asked, sub, err)
		}
	}
}

func TestFromEnvModels_RefusesAModelItWasNotGiven(t *testing.T) {
	srvA, srvB := recordingServer(t), recordingServer(t)
	reg := registryFrom(t, multiDoc)
	c, err := FromEnvModels(Config{Registry: reg, Lookup: mapLookup(map[string]string{
		"LLMWIRE_A_BASE_URL": srvA.URL, "LLMWIRE_A_API_KEY": "ka",
		"LLMWIRE_B_BASE_URL": srvB.URL, "LLMWIRE_B_API_KEY": "kb",
	})}, "ma1", "mb")
	if err != nil {
		t.Fatal(err)
	}
	var nc *ModelNotConfiguredError
	// "other" shares mb's host and key, and is still refused: the list is the
	// contract, not the host.
	_, _, err = c.Chat(context.Background(), ChatRequest{Model: "other", Messages: []Message{User("hi")}})
	if !errors.As(err, &nc) || nc.Model != "other" || !strings.Contains(err.Error(), "ma1, mb") {
		t.Fatalf("err = %v, want a ModelNotConfiguredError naming the configured set", err)
	}
	if _, err := c.Validate(ChatRequest{Model: "other", Messages: []Message{User("hi")}}); !errors.As(err, &nc) {
		t.Errorf("Validate: err = %v", err)
	}
	if _, _, err := c.ChatStream(context.Background(), ChatRequest{Model: "other", Messages: []Message{User("hi")}}); !errors.As(err, &nc) {
		t.Errorf("ChatStream: err = %v", err)
	}
	if _, _, err := c.Embed(context.Background(), EmbedRequest{Model: "other", Inputs: []string{"x"}}); !errors.As(err, &nc) {
		t.Errorf("Embed: err = %v", err)
	}
	if len(srvB.requests()) != 0 {
		t.Error("a refused model reached the wire")
	}

	// The per-model client for listing and raw calls is scoped the same way:
	// it cannot carry b's key to a's models.
	sub, err := c.ForModel("mb")
	if err != nil {
		t.Fatal(err)
	}
	if sub.baseURL != srvB.URL || sub.apiKey != "kb" {
		t.Errorf("ForModel(mb) = %q %q", sub.baseURL, sub.apiKey)
	}
	if _, _, err := sub.Chat(context.Background(), ChatRequest{Model: "ma1", Messages: []Message{User("hi")}}); !errors.As(err, &nc) {
		t.Errorf("sub-client serving another provider's model: err = %v", err)
	}
	if _, err := c.ForModel("other"); !errors.As(err, &nc) {
		t.Errorf("ForModel(other): err = %v", err)
	}
	// Host-level calls need a host: the multi-model client has several.
	if _, _, err := c.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "ForModel") {
		t.Errorf("ListModels on the multi-model client: err = %v", err)
	}
	if _, err := c.RawStream(context.Background(), []byte(`{}`), nil); err == nil || !strings.Contains(err.Error(), "ForModel") {
		t.Errorf("RawStream on the multi-model client: err = %v", err)
	}
	if _, _, err := c.RawPost(context.Background(), routeChat, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "ForModel") {
		t.Errorf("RawPost on the multi-model client: err = %v", err)
	}
}

// no_api_key is per profile: one provider can carry a keyed and a keyless
// model, and each must go out as its own profile says.
func TestFromEnvModels_KeyedAndKeylessOnOneProvider(t *testing.T) {
	srv := recordingServer(t)
	reg := registryFrom(t, `providers:
  h: {}
profiles:
  - id: keyed
    wire_model_id: keyed
    provider: h
    max_tokens_param: max_tokens
  - id: keyless
    wire_model_id: keyless
    provider: h
    no_api_key: true
    max_tokens_param: max_tokens
`)
	c, err := FromEnvModels(Config{Registry: reg, Lookup: mapLookup(map[string]string{
		"LLMWIRE_H_BASE_URL": srv.URL, "LLMWIRE_H_API_KEY": "kh",
	})}, "keyless", "keyed")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"keyed", "keyless"} {
		if _, _, err := c.Chat(context.Background(), ChatRequest{Model: m, Messages: []Message{User("hi")}}); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
	got := srv.requests()
	if len(got) != 2 {
		t.Fatalf("saw %d calls, want 2", len(got))
	}
	if keyed, keyless := got[0].Header.Get("Authorization"), got[1].Header.Get("Authorization"); keyed != "Bearer kh" || keyless != "" {
		t.Errorf("keyed sent %q, keyless %q; want the key on keyed only", keyed, keyless)
	}
}

func TestFromEnvModels_NamesEveryMissingVariable(t *testing.T) {
	reg := registryFrom(t, multiDoc)
	_, err := FromEnvModels(Config{Registry: reg, Lookup: mapLookup(map[string]string{
		"LLMWIRE_A_BASE_URL": "https://a.example", "LLMWIRE_B_BASE_URL": "https://b.example",
	})}, "ma1", "ma2", "mb")
	if err == nil {
		t.Fatal("no error with both keys missing")
	}
	for _, v := range []string{"LLMWIRE_A_API_KEY", "LLMWIRE_B_API_KEY"} {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error does not name %s: %v", v, err)
		}
	}
	// Named once, although two models need it.
	if strings.Count(err.Error(), "LLMWIRE_A_API_KEY") != 1 {
		t.Errorf("LLMWIRE_A_API_KEY named more than once: %v", err)
	}
	var me *MissingEnvError
	if !errors.As(err, &me) {
		t.Errorf("err = %v, want it to unwrap to *MissingEnvError", err)
	}

	var ue *UnknownModelError
	if _, err := FromEnvModels(Config{Registry: reg}, "ma1", "nope"); !errors.As(err, &ue) {
		t.Errorf("unknown id: err = %v", err)
	}
	if _, err := FromEnvModels(Config{Registry: reg}); err == nil {
		t.Error("no models: want an error")
	}
}

func TestFromEnvModels_ExplicitEndpoint(t *testing.T) {
	srv := recordingServer(t)
	reg := registryFrom(t, multiDoc)
	// Wiring the endpoint by hand, as with FromEnv: no variables, one host.
	c, err := FromEnvModels(Config{Registry: reg, BaseURL: srv.URL, APIKey: "k", Lookup: mapLookup(nil)}, "ma1", "mb")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"ma1", "mb"} {
		if _, _, err := c.Chat(context.Background(), ChatRequest{Model: m, Messages: []Message{User("hi")}}); err != nil {
			t.Fatal(err)
		}
	}
	got := srv.requests()
	if len(got) != 2 {
		t.Fatalf("saw %d calls, want 2", len(got))
	}
	if auth := got[0].Header.Get("Authorization"); auth != "Bearer k" {
		t.Errorf("Authorization = %q", auth)
	}

	// One explicit key across two providers would hand one vendor's key to
	// the other's host.
	_, err = FromEnvModels(Config{Registry: reg, APIKey: "k", Lookup: mapLookup(map[string]string{
		"LLMWIRE_A_BASE_URL": "https://a.example", "LLMWIRE_B_BASE_URL": "https://b.example",
	})}, "ma1", "mb")
	if err == nil || !strings.Contains(err.Error(), "APIKey") {
		t.Errorf("err = %v, want the shared key refused", err)
	}
}

// The single-model constructor is untouched: a FromEnv client still serves any
// model on its host.
func TestFromEnv_StillServesAnyModel(t *testing.T) {
	srv := recordingServer(t)
	reg := registryFrom(t, multiDoc)
	c, err := FromEnv("mb", Config{Registry: reg, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Chat(context.Background(), ChatRequest{Model: "other", Messages: []Message{User("hi")}}); err != nil {
		t.Fatalf("FromEnv client refused a sibling model: %v", err)
	}
}
