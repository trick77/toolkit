package fal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/trick77/toolkit/internal/netguard"
)

const (
	testKey = "test-key"
	// hangGuard only ends a test that would otherwise hang.
	hangGuard = 30 * time.Second
)

// fake is fal's queue: submit, status, result and the file host, on one
// server.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	submitPath  string
	payload     map[string]any
	polls       int
	fileAuth    string
	fileFetched bool

	// pending is how many polls answer IN_QUEUE before COMPLETED.
	pending int
	// submitStatus and submitBody, when set, answer the submit.
	submitStatus int
	submitBody   string
	// status, when set, is the status document of every poll.
	status string
	// statusURL, when set, replaces the status URL the submit hands out.
	statusURL string
	// result, when set, is the result document.
	result string
	// polled gets one value per poll when non-nil; hold, when non-nil,
	// blocks each poll until it is closed or the caller gives up.
	polled chan struct{}
	hold   chan struct{}
	// holdAt names the handler hold blocks: "submit", "status", "result" or
	// "file".
	holdAt string
	// statusFails and resultFails are how many of the first polls and result
	// reads answer 502.
	statusFails, resultFails int
	results                  int
	// file and fileType are what the file host serves.
	file     []byte
	fileType string
}

func newFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{t: t, file: pngBytes(t, 8, 8), fileType: "image/png"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /requests/1/status", f.handleStatus)
	mux.HandleFunc("GET /requests/1", f.handleResult)
	mux.HandleFunc("GET /files/out.png", f.handleFile)
	mux.HandleFunc("POST /", f.handleSubmit)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) client(opts ...Option) *Client {
	opts = append([]Option{WithBaseURL(f.srv.URL), WithPollInterval(time.Millisecond)}, opts...)
	c := New(testKey, opts...)
	// The fake's file host is on loopback.
	c.fetchControl = nil
	return c
}

// blockAt makes the named handler hang until the test ends or its caller
// gives up.
func (f *fake) blockAt(handler string) {
	f.hold, f.holdAt = make(chan struct{}), handler
	// Registered after the server's Close, so it runs first and frees the
	// handler.
	f.t.Cleanup(func() { close(f.hold) })
}

// held blocks when handler is the one blockAt named; false when the caller
// gave up.
func (f *fake) held(handler string, r *http.Request) bool {
	if f.hold == nil || f.holdAt != handler {
		return true
	}
	select {
	case <-f.hold:
		return true
	case <-r.Context().Done():
		return false
	}
}

func (f *fake) authed(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Key "+testKey {
		http.Error(w, "no key", http.StatusUnauthorized)
		return false
	}
	return true
}

func (f *fake) handleSubmit(w http.ResponseWriter, r *http.Request) {
	if !f.authed(w, r) {
		return
	}
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.submitPath, f.payload = r.URL.Path, payload
	f.mu.Unlock()
	if !f.held("submit", r) {
		return
	}
	if f.submitStatus != 0 {
		w.WriteHeader(f.submitStatus)
		_, _ = io.WriteString(w, f.submitBody)
		return
	}
	statusURL := f.srv.URL + "/requests/1/status"
	if f.statusURL != "" {
		statusURL = f.statusURL
	}
	_ = json.NewEncoder(w).Encode(map[string]string{
		"request_id": "req-1", "status_url": statusURL, "response_url": f.srv.URL + "/requests/1",
	})
}

func (f *fake) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !f.authed(w, r) {
		return
	}
	f.mu.Lock()
	f.polls++
	failing := f.polls <= f.statusFails
	done := f.polls-f.statusFails > f.pending
	f.mu.Unlock()
	if f.polled != nil {
		select {
		case f.polled <- struct{}{}:
		default:
		}
	}
	if !f.held("status", r) {
		return
	}
	switch {
	case failing:
		http.Error(w, "bad gateway", http.StatusBadGateway)
	case f.status != "":
		_, _ = io.WriteString(w, f.status)
	case done:
		_, _ = io.WriteString(w, `{"status":"COMPLETED"}`)
	default:
		_, _ = io.WriteString(w, `{"status":"IN_QUEUE"}`)
	}
}

func (f *fake) handleResult(w http.ResponseWriter, r *http.Request) {
	if !f.authed(w, r) {
		return
	}
	f.mu.Lock()
	f.results++
	failing := f.results <= f.resultFails
	f.mu.Unlock()
	if !f.held("result", r) {
		return
	}
	if failing {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	if f.result != "" {
		_, _ = io.WriteString(w, f.result)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"images": []map[string]any{{"url": f.srv.URL + "/files/out.png", "content_type": "image/png"}},
	})
}

func (f *fake) handleFile(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.fileAuth, f.fileFetched = r.Header.Get("Authorization"), true
	f.mu.Unlock()
	if !f.held("file", r) {
		return
	}
	w.Header().Set("Content-Type", f.fileType)
	_, _ = w.Write(f.file)
}

func (f *fake) submitted() (string, map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submitPath, f.payload
}

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sizeOf(t *testing.T, payload map[string]any) (int, int) {
	t.Helper()
	size, ok := payload["image_size"].(map[string]any)
	if !ok {
		t.Fatalf("image_size = %v", payload["image_size"])
	}
	return int(size["width"].(float64)), int(size["height"].(float64))
}

func TestGenerate(t *testing.T) {
	f := newFake(t)
	f.pending = 2
	seed := int64(7)
	img, err := f.client().Generate(context.Background(), Request{Prompt: "  a red fox  ", AspectRatio: "16:9", Seed: &seed})
	if err != nil {
		t.Fatal(err)
	}
	path, payload := f.submitted()
	if path != "/"+ModelFlux2Pro {
		t.Errorf("submit path = %q", path)
	}
	if payload["prompt"] != "a red fox" || payload["output_format"] != "png" || payload["seed"] != float64(7) ||
		payload["safety_tolerance"] != "5" || payload["enable_safety_checker"] != false {
		t.Errorf("payload = %v", payload)
	}
	if _, has := payload["image_urls"]; has {
		t.Error("a new picture carries image_urls")
	}
	if w, h := sizeOf(t, payload); w != 1024 || h != 576 {
		t.Errorf("image_size = %dx%d, want 1024x576", w, h)
	}
	want := Image{
		URL: f.srv.URL + "/files/out.png", Mime: "image/png", Width: 1024, Height: 576,
		Model: ModelFlux2Pro, RequestID: "req-1", CostNanoUSD: 30_000_000, Priced: true,
	}
	if img != want {
		t.Errorf("image = %+v, want %+v", img, want)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.polls != 3 {
		t.Errorf("polls = %d, want 3", f.polls)
	}
}

// GPT Image takes other parameters than FLUX.2 and draws lettering at about
// 2 MP.
func TestGenerateGPTImage(t *testing.T) {
	f := newFake(t)
	seed := int64(7)
	img, err := f.client().Generate(context.Background(), Request{
		Prompt: "a poster", Model: "/" + ModelGPTImage2 + "/", AspectRatio: "16:9", Seed: &seed, Format: "jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	path, payload := f.submitted()
	if path != "/"+ModelGPTImage2 {
		t.Errorf("submit path = %q", path)
	}
	if payload["quality"] != "medium" || payload["output_format"] != "jpeg" {
		t.Errorf("payload = %v", payload)
	}
	for _, key := range []string{"seed", "safety_tolerance"} {
		if _, has := payload[key]; has {
			t.Errorf("GPT Image got %s", key)
		}
	}
	if img.Width != 1920 || img.Height != 1088 || img.CostNanoUSD != 40_000_000 || !img.Priced {
		t.Errorf("image = %+v", img)
	}
}

// An edit goes to the model's edit endpoint with the base's pixels, keeps the
// base's shape and is billed for the base too.
func TestGenerateEdit(t *testing.T) {
	f := newFake(t)
	base := pngBytes(t, 320, 180)
	// The declared type is wrong on purpose: the bytes decide.
	img, err := f.client().Generate(context.Background(), Request{Prompt: "at night", Base: &Base{Bytes: base, Mime: "image/jpeg"}})
	if err != nil {
		t.Fatal(err)
	}
	path, payload := f.submitted()
	if path != "/"+ModelFlux2Pro+"/edit" {
		t.Errorf("submit path = %q", path)
	}
	urls, _ := payload["image_urls"].([]any)
	if len(urls) != 1 || !strings.HasPrefix(urls[0].(string), "data:image/png;base64,") {
		t.Errorf("image_urls = %.60v", urls)
	}
	if img.Width != 1024 || img.Height != 576 {
		t.Errorf("size = %dx%d, want the base's 16:9", img.Width, img.Height)
	}
	if img.CostNanoUSD != 45_000_000 {
		t.Errorf("cost = %d, want output plus one base megapixel", img.CostNanoUSD)
	}
}

// One side given completes from the base's shape, not to a square.
func TestGenerateEditWithOneSide(t *testing.T) {
	f := newFake(t)
	img, err := f.client().Generate(context.Background(), Request{
		Prompt: "at night", Width: 1536, Base: &Base{Bytes: pngBytes(t, 1600, 900)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if img.Width != 1536 || img.Height != 864 {
		t.Errorf("size = %dx%d, want 1536x864", img.Width, img.Height)
	}
}

func TestGenerateEditByURL(t *testing.T) {
	f := newFake(t)
	img, err := f.client().Generate(context.Background(), Request{
		Prompt: "at night", Base: &Base{URL: "https://example.com/a.png", Width: 1920, Height: 1080},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, payload := f.submitted()
	if urls, _ := payload["image_urls"].([]any); len(urls) != 1 || urls[0] != "https://example.com/a.png" {
		t.Errorf("image_urls = %v", urls)
	}
	// 1024×576 output, a 1920×1080 base rounds up to two megapixels.
	if img.Width != 1024 || img.Height != 576 || img.CostNanoUSD != 60_000_000 {
		t.Errorf("image = %+v", img)
	}
}

func TestGenerateReportsFalsSizeAndUnpricedModel(t *testing.T) {
	f := newFake(t)
	f.result = `{"images":[{"url":"https://files.example/x.jpg","content_type":"image/jpeg; q=1","width":640,"height":480}]}`
	img, err := f.client().Generate(context.Background(), Request{Prompt: "x", Model: "fal-ai/other"})
	if err != nil {
		t.Fatal(err)
	}
	if img.Width != 640 || img.Height != 480 || img.Mime != "image/jpeg" || img.Priced || img.CostNanoUSD != 0 {
		t.Errorf("image = %+v", img)
	}
}

func TestGenerateRejectsBadRequests(t *testing.T) {
	f := newFake(t)
	big := strings.Repeat("x", MaxPromptRunes+1)
	for name, req := range map[string]Request{
		"no prompt":        {Prompt: "  "},
		"long prompt":      {Prompt: big},
		"bad format":       {Prompt: "x", Format: "webp"},
		"bad aspect":       {Prompt: "x", AspectRatio: "wide"},
		"tiny":             {Prompt: "x", Width: 32, Height: 32},
		"negative":         {Prompt: "x", Width: -1, Height: 512},
		"over 4 MP":        {Prompt: "x", Width: 4096, Height: 4096},
		"overflowing":      {Prompt: "x", Width: 1 << 40, Height: 1 << 40},
		"empty base":       {Prompt: "x", Base: &Base{}},
		"base both":        {Prompt: "x", Base: &Base{Bytes: []byte("x"), URL: "https://example.com/a.png"}},
		"base file scheme": {Prompt: "x", Base: &Base{URL: "file://localhost/etc/passwd"}},
		"base of no type":  {Prompt: "x", Base: &Base{Bytes: []byte("x")}},
	} {
		if _, err := f.client().Generate(context.Background(), req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if path, _ := f.submitted(); path != "" {
		t.Errorf("a refused request reached fal at %q", path)
	}
}

func TestGenerateModeration(t *testing.T) {
	for name, set := range map[string]func(*fake){
		"submit 422": func(f *fake) {
			f.submitStatus = http.StatusUnprocessableEntity
			f.submitBody = `{"detail":[{"type":"content_policy_violation","msg":"refused"}]}`
		},
		"status document": func(f *fake) {
			f.status = `{"status":"ERROR","error_type":"content_policy_violation","error":{"x":1}}`
		},
		"flagged picture": func(f *fake) {
			f.result = `{"images":[{"url":"https://files.example/black.png"}],"has_nsfw_concepts":[true]}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			set(f)
			if _, err := f.client().Generate(context.Background(), Request{Prompt: "x"}); !errors.Is(err, ErrModerated) {
				t.Fatalf("err = %v, want ErrModerated", err)
			}
		})
	}
}

// fal echoes the rejected input: a prompt holding "moderate" must not turn a
// validation failure into a refusal.
func TestGenerateValidationErrorIsNotModeration(t *testing.T) {
	f := newFake(t)
	f.submitStatus = http.StatusUnprocessableEntity
	f.submitBody = `{"detail":[{"type":"value_error","msg":"too wide","input":"a moderate breeze"}]}`
	_, err := f.client().Generate(context.Background(), Request{Prompt: "a moderate breeze"})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || errors.Is(err, ErrModerated) {
		t.Fatalf("err = %v, want an HTTPError that is no refusal", err)
	}
	if httpErr.Stage != "submit" || httpErr.Status != http.StatusUnprocessableEntity || !strings.Contains(httpErr.Body, "too wide") {
		t.Errorf("HTTPError = %+v", httpErr)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Error("the error carries the key")
	}
}

// The echo of a long prompt does not hide that either: the reply is read whole
// to judge it, the error keeps its start.
func TestGenerateLongValidationErrorIsNotModeration(t *testing.T) {
	prompt := "a moderate breeze " + strings.Repeat("x", MaxPromptRunes-100)
	f := newFake(t)
	f.submitStatus = http.StatusUnprocessableEntity
	f.submitBody = `{"detail":[{"type":"value_error","msg":"too wide","input":{"prompt":"` + prompt + `","pad":"` + prompt + `"}}]}`
	_, err := f.client().Generate(context.Background(), Request{Prompt: prompt})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || errors.Is(err, ErrModerated) {
		t.Fatalf("err = %.200v, want an HTTPError that is no refusal", err)
	}
	if len(httpErr.Body) > 4096 || !strings.Contains(httpErr.Body, "too wide") {
		t.Errorf("Body of %d bytes: %.100s", len(httpErr.Body), httpErr.Body)
	}
}

// More time never means less polling: the reserve for reading the result
// shrinks with what is left.
func TestPollBudget(t *testing.T) {
	last := time.Duration(0)
	for left := time.Second; left <= 3*time.Minute; left += time.Second {
		got := pollBudget(DefaultPollTimeout, left)
		if got < last || got >= left {
			t.Fatalf("%v left: %v of polling, %v with a second less", left, got, last)
		}
		last = got
	}
	if last != DefaultPollTimeout {
		t.Errorf("3m left: %v, want the full %v", last, DefaultPollTimeout)
	}
	if got := pollBudget(DefaultPollTimeout, time.Minute); got != time.Minute-resultReserve {
		t.Errorf("1m left: %v, want all but the reserve", got)
	}
}

func TestGenerateStatusFailures(t *testing.T) {
	for name, tc := range map[string]struct{ status, want string }{
		"error string":      {`{"status":"ERROR","error":"gpu on fire"}`, "gpu on fire"},
		"unexpected status": {`{"status":"LOST"}`, "unexpected status: LOST"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.status = tc.status
			_, err := f.client().Generate(context.Background(), Request{Prompt: "x"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// A queue URL on another host never sees the key.
func TestGenerateKeepsTheKeyOnTheBaseHost(t *testing.T) {
	var hits int
	var mu sync.Mutex
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer foreign.Close()
	f := newFake(t)
	f.statusURL = foreign.URL + "/requests/1/status"
	_, err := f.client().Generate(context.Background(), Request{Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "refusing to send the key") {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Errorf("the foreign host got %d requests", hits)
	}
}

func TestGenerateCanceled(t *testing.T) {
	f := newFake(t)
	f.pending = 1 << 30
	f.polled = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := f.client().Generate(ctx, Request{Prompt: "x"})
		errc <- err
	}()
	select {
	case <-f.polled:
	case <-time.After(hangGuard):
		t.Fatal("no poll")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "generation canceled") {
			t.Fatalf("err = %v, want a cancellation", err)
		}
	case <-time.After(hangGuard):
		t.Fatal("Generate did not return")
	}
}

func TestGeneratePollTimeout(t *testing.T) {
	f := newFake(t)
	f.blockAt("status")
	_, err := f.client(WithPollTimeout(20*time.Millisecond)).Generate(context.Background(), Request{Prompt: "x"})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a poll timeout", err)
	}
	// fal took the request: the error says which one.
	var reqErr *RequestError
	if !errors.As(err, &reqErr) || reqErr.RequestID != "req-1" {
		t.Fatalf("err = %v, want a RequestError for req-1", err)
	}
}

// No call hangs on a server that never answers, even with a context without
// a deadline: each step has its own bound.
func TestCallsAreBounded(t *testing.T) {
	short := 20 * time.Millisecond
	for name, tc := range map[string]struct {
		opt       Option
		afterTook bool
	}{
		"submit": {func(c *Client) { c.submitTimeout = short }, false},
		"result": {func(c *Client) { c.resultTimeout = short }, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.blockAt(name)
			_, err := f.client(tc.opt).Generate(context.Background(), Request{Prompt: "x"})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want a deadline", err)
			}
			var reqErr *RequestError
			if errors.As(err, &reqErr) != tc.afterTook {
				t.Fatalf("err = %v, RequestError wanted: %v", err, tc.afterTook)
			}
		})
	}
	t.Run("fetch", func(t *testing.T) {
		f := newFake(t)
		f.blockAt("file")
		c := f.client()
		c.fetchTimeout = short
		_, _, err := c.Fetch(context.Background(), f.srv.URL+"/files/out.png")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want a deadline", err)
		}
	})
}

// One failed read after the submit must not lose a picture fal renders and
// bills: a transient failure is read again.
func TestGenerateRetriesTransientFailures(t *testing.T) {
	for name, set := range map[string]func(*fake){
		"poll":   func(f *fake) { f.statusFails = 1 },
		"result": func(f *fake) { f.resultFails = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			set(f)
			img, err := f.client().Generate(context.Background(), Request{Prompt: "x"})
			if err != nil {
				t.Fatal(err)
			}
			if img.URL != f.srv.URL+"/files/out.png" {
				t.Errorf("image = %+v", img)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.polls != 1+f.statusFails || f.results != 1+f.resultFails {
				t.Errorf("polls = %d, result reads = %d", f.polls, f.results)
			}
		})
	}
}

// An answer that will not change is not read again, and names the request.
func TestGenerateReadsAnUnreadableResultOnce(t *testing.T) {
	f := newFake(t)
	f.result = `not json`
	_, err := f.client().Generate(context.Background(), Request{Prompt: "x"})
	var reqErr *RequestError
	if !errors.As(err, &reqErr) || reqErr.RequestID != "req-1" || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("err = %v, want a RequestError for req-1", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.results != 1 {
		t.Errorf("result read %d times", f.results)
	}
}

// Fetch reaches public addresses only: the URL comes from a reply, and a
// redirect may point anywhere.
func TestFetchRefusesNonPublicAddresses(t *testing.T) {
	f := newFake(t)
	_, _, err := New(testKey).Fetch(context.Background(), f.srv.URL+"/files/out.png")
	if err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("err = %v, want a refusal", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fileFetched {
		t.Error("the loopback file host was reached")
	}
}

// The guard judges every connection, so a public-looking URL cannot redirect
// into the LAN.
func TestFetchRefusesRedirectToNonPublicAddress(t *testing.T) {
	f := newFake(t)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.168.1.10/x.png", http.StatusFound)
	}))
	defer redirect.Close()
	c := f.client()
	// Lets the first hop reach the loopback redirector, guards the rest.
	c.fetchControl = func(network, address string, conn syscall.RawConn) error {
		if strings.HasPrefix(address, "127.0.0.1:") {
			return nil
		}
		return netguard.Control(network, address, conn)
	}
	_, _, err := c.Fetch(context.Background(), redirect.URL+"/x.png")
	if err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

func TestFetch(t *testing.T) {
	f := newFake(t)
	c := f.client()
	body, mime, err := c.Fetch(context.Background(), f.srv.URL+"/files/out.png")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, f.file) || mime != "image/png" {
		t.Errorf("got %d bytes of %q", len(body), mime)
	}
	f.mu.Lock()
	fetched, auth := f.fileFetched, f.fileAuth
	f.mu.Unlock()
	if !fetched || auth != "" {
		t.Errorf("file host saw Authorization %q", auth)
	}

	c.maxImage = int64(len(f.file)) - 1
	if _, _, err := c.Fetch(context.Background(), f.srv.URL+"/files/out.png"); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("oversized image: err = %v", err)
	}
	if _, _, err := c.Fetch(context.Background(), f.srv.URL+"/files/missing.png"); err == nil {
		t.Error("a missing file is no error")
	}
	if _, _, err := c.Fetch(context.Background(), "file://localhost/etc/passwd"); err == nil || !strings.Contains(err.Error(), "must be http or https") {
		t.Errorf("file URL: err = %v", err)
	}
}

// Without an image type in the header the bytes tell, not the URL's extension.
func TestFetchSniffsTheType(t *testing.T) {
	f := newFake(t)
	f.file, f.fileType = []byte("GIF89a"), "application/octet-stream"
	_, mime, err := f.client().Fetch(context.Background(), f.srv.URL+"/files/out.png")
	if err != nil || mime != "image/gif" {
		t.Fatalf("mime = %q, err = %v", mime, err)
	}
}
