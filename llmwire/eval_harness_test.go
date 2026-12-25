package llmwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Harness for the live probes.
//
// These tests call real, paid endpoints. They exist because published model
// catalogues disagree with each other and with the endpoints themselves, so the
// only trustworthy source for a profile bit is a measurement.
//
// Everything here is gated on LLMWIRE_EVAL=1 and skips otherwise, which is what
// keeps CI from ever calling out. The gate is an env check with t.Skip rather
// than a build tag on purpose: a build tag hides this file from gofmt, go vet
// and the compiler, so it would rot unnoticed between the rare runs.
//
// SECRETS. Keys are read from the environment only. There is no literal, no
// fixture and no fallback: a missing key skips with a named reason. Nothing here
// prints a key, a full URL, or a raw request body — observations go through
// Redact and URLs through redactURL, because the findings note these probes
// produce is a committed artefact.

const evalEnvVar = "LLMWIRE_EVAL"

// --- spend guard --------------------------------------------------------------

// The probes deliberately provoke error paths and unknown behaviour, so an
// unbounded or looping run is a live cost risk. Four independent limits, all
// fail-closed, all raisable but none disableable.
const (
	// defaultMaxCalls trips independently of cost. It is the one that catches a
	// retry loop or a test that never terminates, where each call is cheap but
	// the count is not. It holds for one provider's probes
	// (MiMoEffortLadderIsReal alone is 40 calls); all providers at once pass it
	// and need it raised, or the run dies partway with "eval call ceiling
	// reached". The USD breaker below is the one that bounds real spend.
	defaultMaxCalls = 160
	// defaultMaxUSD is a circuit breaker, not a budget. It holds for a staged
	// run of the cheap models; one Claude model's probes alone read $0.76 to
	// $0.88 (FINDINGS.md), so a full run needs it raised.
	defaultMaxUSD = 0.50
	// defaultSuiteDeadline bounds the whole run, so an abort still reaches the
	// spend summary. go test's own timeout defaults to the same 10 minutes and
	// kills the process without one: run with a longer -timeout.
	defaultSuiteDeadline = 10 * time.Minute
	// probeMaxTokens is the per-call completion cap. Every probe asks a
	// one-sentence question whose ANSWER does not matter — what matters is
	// whether the endpoint accepted the request — so this only has to be large
	// enough that a rejection is distinguishable from a truncation.
	probeMaxTokens = 64
)

// evalRate is a conservative upper-bound price, used ONLY by the spend guard.
//
// It is deliberately not a pricing table and must never become one. Published
// rates for these models conflict by 2x or more between models.dev and the
// vendors' own pages, and the Token Plan hosts bill subscription credits rather
// than dollars at all. So each figure below is the HIGHEST published rate found,
// which makes the guard over-estimate spend and trip early. Over-estimating is
// the correct failure direction for a circuit breaker; the real accounting is
// the profiles' cost blocks, with source_url and verified_on.
type evalRate struct{ inputPerM, outputPerM float64 }

var evalRates = map[string]evalRate{
	// docs.z.ai publishes 0.15/0.50; models.dev has 0.075/0.25. Higher wins.
	"glm-5.3-flash": {0.15, 0.50},
	// V2.6 is priced identically to the retired V2.5 pair on the vendor page
	// (0.435/0.87 and 0.14/0.28), and models.dev carries no v2.6 entry at all,
	// so there is no third-party figure to be higher. The V2.5 over-bounds
	// are kept rather than tightened to the vendor rate: over-estimating is
	// the correct direction for a breaker. -pro's 1.00/3.00 is what ismimodown
	// vendored; flash's 0.40/2.00 came in with mimo-v2.5 at Phase 0 with no
	// source recorded, and stands at ~3x/7x the vendor's 0.14/0.28. Never
	// tighten either to the vendor figure. Reached over a Token Plan host this is credits, not dollars —
	// the USD figure is a proxy bound, which is all a circuit breaker needs.
	"mimo-v2.6-pro":   {1.00, 3.00},
	"mimo-v2.6-flash": {0.40, 2.00},
	// Model page 0.75/4.50, standard tier; no probe runs against it yet, the
	// entry is here so the first one is metered rather than breaker-tripped.
	"gpt-5.4-mini": {0.75, 4.50},
	// Model page 2.50/15.00, standard tier under 272K input tokens.
	"gpt-5.4": {2.50, 15.00},
	// Model page 5.00/30.00, standard tier under 272K input tokens.
	"gpt-5.5": {5.00, 30.00},
	// Pricing page long-context rates (> 272K input), the highest published:
	// cache write 5.00 (above long-context input 4.00) and output 15.00,
	// against 2.00/10.00 under the threshold.
	"gpt-6.1-sol": {5.00, 15.00},
	// Pricing page 2026-11-20, the same rates as gpt-6.1-sol: long-context
	// 30-minute cache write 5.00, output 15.00. Fast (2x) and Ultrafast (3x,
	// 6x from 2027-03-01) are service_tier lanes no probe sends.
	"gpt-6.2-sol": {5.00, 15.00},
	// Pricing page 2026-10-26: the dearest input lane is the one-hour cache
	// write at 8.00 (base input 4.00); output 20.00. Fast mode (2x) is
	// refused in plan, so its 40.00 is not a lane a probe reaches.
	"claude-opus-5-5": {8.00, 20.00},
	// Skill reference 2026-12-10: the rates of claude-opus-5-5.
	"claude-opus-5-6": {8.00, 20.00},
	// Skill reference 2026-11-03: the dearest input lane is the one-hour
	// cache write at 16.00 (base input 8.00); output 40.00.
	"claude-fable-5-2": {16.00, 40.00},
	// Pricing page 2026-12-18, the long-context row: 30-minute cache write 0.25
	// is the dearest input lane. The decisions endpoint charges no output; the
	// page's 0.75 for the model's others is kept as the over-bound.
	"gpt-6-luna": {0.25, 0.75},
	// No Microsoft page gives a rate. A bound, well over the 0.042 input that
	// LiteLLM's table has for the 1.0 model; output is not billed.
	"microsoft-decision-1.1": {0.25, 0.25},
	// docs.grok.com models page 2026-12-25, the row from 200k prompt tokens
	// up: 4.00 input, 12.00 output, against 2.00/6.00 below it.
	"grok-4.7": {4.00, 12.00},
}

// meter accumulates spend across the whole run. Shared by every probe, because
// a per-test budget would let N tests each spend the maximum.
type meter struct {
	mu       sync.Mutex
	calls    int
	usd      float64
	tokens   int64
	perModel map[string]int64
	deadline time.Time

	maxCalls int
	maxUSD   float64
}

// Built in init, AFTER .env is loaded: a package-level initialiser would read
// the budget variables before the file could supply them, and a ceiling
// written there would silently run under the default.
var theMeter *meter

func init() {
	if os.Getenv(evalEnvVar) == "1" {
		loadDotEnv(".env")
	}
	theMeter = newMeter()
}

func newMeter() *meter {
	return &meter{
		perModel: map[string]int64{},
		deadline: time.Now().Add(envLimit("LLMWIRE_EVAL_DEADLINE", defaultSuiteDeadline, time.ParseDuration)),
		maxCalls: envLimit("LLMWIRE_EVAL_MAX_CALLS", defaultMaxCalls, strconv.Atoi),
		maxUSD: envLimit("LLMWIRE_EVAL_MAX_USD", defaultMaxUSD, func(s string) (float64, error) {
			return strconv.ParseFloat(s, 64)
		}),
	}
}

// reserve is called BEFORE every request. Checking up front is what bounds the
// overshoot to a single call: a check that only ran afterwards would let the
// last call be arbitrarily large.
//
// It fails the calling test rather than returning an error, because there is no
// sensible way for a probe to continue once the run is over budget.
func (m *meter) reserve(t *testing.T, model string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()

	if time.Now().After(m.deadline) {
		t.Fatalf("eval suite deadline exceeded after %d calls — aborting", m.calls)
	}
	if m.calls >= m.maxCalls {
		t.Fatalf("eval call ceiling reached (%d) — aborting before calling %s", m.maxCalls, model)
	}
	if m.usd >= m.maxUSD {
		t.Fatalf("eval spend ceiling reached ($%.4f of $%.2f) — aborting before calling %s",
			m.usd, m.maxUSD, model)
	}
	m.calls++
}

// record adds one call's usage. A model with no rate is charged the WHOLE
// remaining budget, never zero: an unpriced model must not be able to spend
// unmetered, and tripping early on an unknown model is the safe direction.
func (m *meter) record(model string, u Usage) {
	m.mu.Lock()
	defer m.mu.Unlock()

	in, out := valueOr(u.Input.Total, 0), valueOr(u.Output.Total, 0)
	m.tokens += in + out
	m.perModel[model] += in + out

	rate, known := evalRates[model]
	if !known {
		m.usd = m.maxUSD
		return
	}
	m.usd += float64(in)/1e6*rate.inputPerM + float64(out)/1e6*rate.outputPerM
}

func (m *meter) summary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "eval spend: %d calls, %d tokens, ~$%.5f (ceiling $%.2f)",
		m.calls, m.tokens, m.usd, m.maxUSD)
	for model, tok := range m.perModel {
		fmt.Fprintf(&b, "\n  %-16s %d tokens", model, tok)
	}
	return b.String()
}

// TestMain prints the spend summary after the run, so the cost of a full pass is
// a known number rather than a surprise on an invoice.
func TestMain(m *testing.M) {
	code := m.Run()
	if os.Getenv(evalEnvVar) == "1" && theMeter.calls > 0 {
		fmt.Fprintln(os.Stderr, theMeter.summary())
	}
	os.Exit(code)
}

// loadDotEnv exports KEY=value lines from a gitignored .env into the process,
// only under the eval gate and only for names not already set, so a value in
// the real environment always wins. It is the file .env.example describes;
// sourcing it by hand before every run is what people get wrong. A missing file
// is nothing: the probes then skip with the usual named reason. CI has no .env.
//
// Accepts the common dotenv spellings: an "export " prefix and a value wrapped
// in matching quotes. Anything else is taken literally, which for a key or a
// URL means a 401 rather than a named skip, so the file is kept bare.
func loadDotEnv(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if n := len(v); n >= 2 && (v[0] == '"' || v[0] == '\'') && v[n-1] == v[0] {
			v = v[1 : n-1]
		}
		if !ok || v == "" {
			continue
		}
		// Empty counts as unset, matching how endpoint.client reads it: an
		// exported-but-empty name in a shell profile must not shadow the file.
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
}

// --- gating -------------------------------------------------------------------

// evalGate skips unless the run was asked for explicitly.
func evalGate(t *testing.T) {
	t.Helper()
	if os.Getenv(evalEnvVar) != "1" {
		t.Skipf("live probe: set %s=1 to run (calls a real, paid endpoint)", evalEnvVar)
	}
}

// endpoint names one upstream under test: the provider as profiles.yaml names
// it. The host is the provider's shipped base_url, the same contract FromEnv
// enforces: a LLMWIRE_<PROVIDER>_BASE_URL beside a shipped host fails the run
// rather than silently measuring some other host. The key comes from the
// environment only and is never defaulted to a literal.
type endpoint struct {
	name       string
	baseURLVar string
	apiKeyVar  string
}

var (
	mimoEndpoint = endpoint{"mimo", "LLMWIRE_MIMO_BASE_URL", "LLMWIRE_MIMO_API_KEY"}
	zaiEndpoint  = endpoint{"zai", "LLMWIRE_ZAI_BASE_URL", "LLMWIRE_ZAI_API_KEY"}
	// anthropicEndpoint is below plan, for RawPost probes of what plan
	// refuses (thinking disabled, forced tool choice, temperature).
	anthropicEndpoint = endpoint{"anthropic", "LLMWIRE_ANTHROPIC_BASE_URL", "LLMWIRE_ANTHROPIC_API_KEY"}
	// openaiEndpoint is below plan too, for the Responses probes' raw bodies.
	openaiEndpoint = endpoint{"openai", "LLMWIRE_OPENAI_BASE_URL", "LLMWIRE_OPENAI_API_KEY"}
	xaiEndpoint    = endpoint{"xai", "LLMWIRE_XAI_BASE_URL", "LLMWIRE_XAI_API_KEY"}
)

// client builds a Client for an endpoint, or skips with a named reason.
//
// A missing key SKIPS rather than failing: an incomplete local setup should not
// look like a broken library.
func (e endpoint) client(t *testing.T) *Client {
	t.Helper()
	return e.clientWithin(t, probeCallTimeout)
}

// probeCallTimeout is the whole-call bound of a probe client, which stream()
// reads back off the client. Deliberately shorter than production: a probe that hangs
// should fail the run quickly, and almost none of these questions needs a long
// answer.
const probeCallTimeout = 3 * time.Minute

// clientWithin is client with another whole-call bound, for the one kind of
// probe whose question IS a long answer: a reasoning count read off an
// uncapped call, which a 3-minute cut would turn into a floor.
func (e endpoint) clientWithin(t *testing.T, callTimeout time.Duration) *Client {
	t.Helper()
	evalGate(t)
	pv, err := Default().Provider(e.name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(os.Getenv(e.baseURLVar)) != "" {
		t.Fatalf("live probe: %s is set but the host for %s is the library's; delete the variable, "+
			"or the findings describe a host the profile does not name", e.baseURLVar, e.name)
	}
	key := strings.TrimSpace(os.Getenv(e.apiKeyVar))
	if key == "" {
		t.Skipf("live probe: %s is not set", e.apiKeyVar)
	}
	t.Logf("probing %s at %s", e.name, redactURL(pv.BaseURL))
	return New(Config{
		BaseURL: pv.BaseURL,
		APIKey:  key,
		// The host's own key header and required headers, as FromEnv sends.
		APIKeyHeader:  pv.APIKeyHeader,
		Headers:       pv.Headers,
		HeaderTimeout: 60 * time.Second,
		IdleTimeout:   90 * time.Second,
		CallTimeout:   callTimeout,
	})
}

// probeClient is a FromEnv client for one Messages or Responses profile, or a
// skip. A gateway without the catalog alias fakes the stream (responses.go
// head comment): the first byte is the whole answer, so the header bound has to
// cover a long call too.
func probeClient(t *testing.T, model string) *Client {
	t.Helper()
	evalGate(t)
	c, err := FromEnv(model, Config{
		HeaderTimeout: 3 * time.Minute,
		IdleTimeout:   90 * time.Second,
		CallTimeout:   5 * time.Minute,
	})
	if err != nil {
		t.Skipf("live probe: %v", err)
	}
	return c
}

// eachModel runs fn once per model, as a subtest.
func eachModel(t *testing.T, models []string, fn func(t *testing.T, model string)) {
	t.Helper()
	for _, model := range models {
		t.Run(model, func(t *testing.T) { fn(t, model) })
	}
}

// --- request helpers -----------------------------------------------------------

// foxFiller is a prompt past the vendors' cache minimums.
var foxFiller = strings.Repeat("The quick brown fox jumps over the lazy dog near the riverbank at dawn. ", 400)

// meteredChat is one metered typed call.
func meteredChat(t *testing.T, c *Client, model string, req ChatRequest) (*ChatResponse, []Warning, error) {
	t.Helper()
	req.Model = model
	theMeter.reserve(t, model)
	resp, warnings, err := c.Chat(context.Background(), req)
	if resp != nil {
		theMeter.record(model, resp.Usage)
	}
	return resp, warnings, err
}

// postRaw posts a hand-built body below plan, metered, and returns the 200
// body or the APIError. parse is the route's own usage parser: Messages has its
// cache lanes beside input_tokens, so the wrong one mis-meters a paid call.
func postRaw(t *testing.T, ep endpoint, route, model string, b body, parse func(json.RawMessage) Usage) (json.RawMessage, *APIError) {
	t.Helper()
	c := ep.client(t)
	b["model"] = model
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	theMeter.reserve(t, model)
	resp, _, err := c.RawPost(context.Background(), route, raw)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("FINDING transport failure: %v", err)
		}
		return nil, apiErr
	}
	var w struct {
		Usage json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(resp, &w)
	theMeter.record(model, parse(w.Usage))
	return resp, nil
}

// body is a chat-completions request under construction. Probes build raw maps
// rather than a typed request because the whole point is to send shapes a
// validated type would refuse.
type body map[string]any

// probeBody returns a minimal streaming request for a model. Callers add or
// override fields to isolate the one parameter under test.
func probeBody(model, prompt string) body {
	return body{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": prompt}},
		"stream":   true,
	}
}

// stream sends a request and returns the result, metering the call. The model
// is read back out of the body so the meter always attributes spend to what was
// actually sent. The bound is the client's own whole-call cap, so a
// clientWithin client's longer bound reaches the call without being restated.
func stream(t *testing.T, c *Client, b body) (StreamResult, error) {
	t.Helper()
	model, _ := b["model"].(string)
	theMeter.reserve(t, model)

	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal probe body: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.cap)
	defer cancel()

	res, err := c.RawStream(ctx, raw, nil)
	theMeter.record(model, res.Usage)
	return res, err
}

// accepted reports whether the endpoint took the request, and renders the
// rejection for a findings note when it did not.
//
// A truncation (finish_reason "length") counts as ACCEPTED: the parameter under
// test was honoured, and the answer being cut off is this harness's own tiny
// token cap doing its job.
func accepted(err error) (bool, string) {
	if err == nil {
		return true, ""
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return false, fmt.Sprintf("status=%d code=%s param=%s message=%s",
			apiErr.StatusCode, apiErr.Code, apiErr.Param, Redact(apiErr.Message))
	}
	return false, Redact(err.Error())
}

// --- env helpers ---------------------------------------------------------------

// envLimit reads one of the meter's bounds. A value that is set and unusable
// panics: falling back to the default would run with a higher limit than the
// one asked for.
func envLimit[T int | float64 | time.Duration](name string, def T, parse func(string) (T, error)) T {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := parse(v)
	if err != nil || n <= 0 || math.IsNaN(float64(n)) {
		panic(fmt.Sprintf("%s=%q is not a positive limit", name, v))
	}
	return n
}

func TestEnvLimit(t *testing.T) {
	const name = "LLMWIRE_TEST_LIMIT"
	t.Setenv(name, "")
	if got := envLimit(name, 7, strconv.Atoi); got != 7 {
		t.Errorf("unset: %d, want the default", got)
	}
	t.Setenv(name, "3")
	if got := envLimit(name, 7, strconv.Atoi); got != 3 {
		t.Errorf("set: %d, want 3", got)
	}
	for _, v := range []string{"0", "-1", "$1", "0,5"} {
		t.Setenv(name, v)
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%q was accepted", v)
				}
			}()
			envLimit(name, 7, strconv.Atoi)
		}()
	}
}

func valueOr(p *int64, def int64) int64 {
	if p == nil {
		return def
	}
	return *p
}
