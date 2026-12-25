// Package fal generates and edits images through fal.ai's queue API: submit,
// poll, read the result. It knows two models, FLUX.2 pro for pictures without
// writing and GPT Image 2 for pictures with lettering, and what fal bills for
// each call.
package fal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/trick77/toolkit/internal/netguard"
)

const (
	// DefaultBaseURL is fal's queue.
	DefaultBaseURL = "https://queue.fal.run"

	// ModelFlux2Pro draws pictures without writing; the default.
	ModelFlux2Pro = "fal-ai/flux-2-pro"
	// ModelGPTImage2 renders legible lettering (a logo, a sign, a cover with
	// its title).
	ModelGPTImage2 = "openai/gpt-image-2"

	// DefaultPollTimeout is how long a generation is polled: GPT Image took
	// over a minute for a dense ~2 MP picture.
	DefaultPollTimeout = 2*time.Minute + 20*time.Second
	// MaxPromptRunes is the longest prompt Generate takes.
	MaxPromptRunes = 4000
	// MaxBaseBytes is fal's limit for an image to edit. Sent as bytes it rides
	// along as a base64 data URI, a third larger.
	MaxBaseBytes = 20 << 20
	// MaxImageBytes is the largest image Fetch downloads.
	MaxImageBytes = 25 << 20

	defaultPollInterval = 750 * time.Millisecond
	// attemptTimeout bounds one read of a queue document (see attempt).
	attemptTimeout = 30 * time.Second
	// resultReserve is what a call with a deadline keeps back from polling
	// for reading the result and downloading the image (see pollBudget).
	resultReserve = 20 * time.Second
	// gptImageQuality is the quality every GPT Image request asks for. fal's
	// default is high: about four times medium's price (1920×1080: $0.158 vs
	// $0.040). gptImage2Prices follows it.
	gptImageQuality = "medium"
	// maxSafetyTolerance is the most permissive value of FLUX.2's "1".."5"
	// tolerance enum (1 strictest).
	maxSafetyTolerance = "5"
	maxJSONBytes       = 1 << 20
)

// ErrModerated is in the chain of every error for a prompt or picture fal's
// moderation refused.
var ErrModerated = errors.New("blocked by fal's content moderation")

// HTTPError is a non-2xx answer of fal's queue. Body is the start of fal's
// reply, which may echo the request, prompt included.
type HTTPError struct {
	// Stage is the step that failed: "submit", "poll" or "result".
	Stage  string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("fal %s failed: status %d: %s", e.Stage, e.Status, e.Body)
}

// RequestError is every error of Generate after fal took the request: fal
// may still render and bill it. RequestID names it at fal.
type RequestError struct {
	RequestID string
	Err       error
}

func (e *RequestError) Error() string {
	return fmt.Sprintf("%v (fal request %s)", e.Err, e.RequestID)
}

func (e *RequestError) Unwrap() error { return e.Err }

// transportError marks a request that got no answer: worth another try.
type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

// transient reports whether a queue read may succeed when repeated: no
// answer, or one that says the queue is busy or briefly broken.
func transient(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status == http.StatusRequestTimeout || he.Status == http.StatusTooManyRequests || he.Status >= 500
	}
	return false
}

// Client talks to fal with one key. Safe for concurrent use.
type Client struct {
	key           string
	baseURL       string
	http          *http.Client
	files         *http.Client
	pollInterval  time.Duration
	pollTimeout   time.Duration
	submitTimeout time.Duration
	resultTimeout time.Duration
	fetchTimeout  time.Duration
	maxImage      int64
	// fetchControl guards every connection Fetch opens; tests clear it to
	// reach a loopback server.
	fetchControl func(network, address string, c syscall.RawConn) error
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the client for the queue's requests; default
// http.DefaultClient. Fetch does not use it: it dials through its own guarded
// transport.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.http = h
		}
	}
}

// WithBaseURL points the client at another queue (a test server).
func WithBaseURL(base string) Option {
	return func(c *Client) {
		if base = strings.TrimRight(strings.TrimSpace(base), "/"); base != "" {
			c.baseURL = base
		}
	}
}

// WithPollTimeout sets how long a generation is polled; default
// DefaultPollTimeout.
func WithPollTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.pollTimeout = d
		}
	}
}

// WithPollInterval sets the pause between two polls; default 750 ms.
func WithPollInterval(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.pollInterval = d
		}
	}
}

// WithSubmitTimeout bounds the submit; default 2 min, an edit uploads its
// base image with it.
func WithSubmitTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.submitTimeout = d
		}
	}
}

// WithResultTimeout bounds reading the result once the picture is done;
// default 1 min.
func WithResultTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.resultTimeout = d
		}
	}
}

// WithFetchTimeout bounds one Fetch, download included; default 1 min.
func WithFetchTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.fetchTimeout = d
		}
	}
}

// New returns a client for the fal key.
func New(key string, opts ...Option) *Client {
	c := &Client{
		key:           key,
		baseURL:       DefaultBaseURL,
		http:          http.DefaultClient,
		pollInterval:  defaultPollInterval,
		pollTimeout:   DefaultPollTimeout,
		submitTimeout: 2 * time.Minute,
		resultTimeout: time.Minute,
		fetchTimeout:  time.Minute,
		maxImage:      MaxImageBytes,
		fetchControl:  netguard.Control,
	}
	// The image URL comes from fal's reply, and a redirect may lead anywhere:
	// every connection is checked after name resolution. No proxy: the guard
	// would judge the proxy's address instead of the file host's.
	c.files = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: c.fetchControl}
			return d.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        4,
		IdleConnTimeout:     90 * time.Second,
	}}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Request asks for one image.
type Request struct {
	Prompt string
	// Model is a fal model id; empty is ModelFlux2Pro.
	Model string
	// AspectRatio shapes the picture when Width and Height are not both
	// given: "16:9", "3:4", any ratio ParseAspect reads. Empty is square, or
	// the base image's shape for an edit.
	AspectRatio string
	// Width and Height in pixels, 0 for unset. Both set win over AspectRatio;
	// one set completes from it. Without a size FLUX.2 draws within
	// 1024×1024, GPT Image at about 2 MP. The size sent is fitted to the
	// model's grid and limits: Image reports it.
	Width, Height int
	// Format is "png" (default) or "jpeg".
	Format string
	// Seed makes a FLUX.2 picture repeatable; GPT Image takes none.
	Seed *int64
	// Base, when set, is the image to edit: the model works on its pixels.
	Base *Base
}

// Base is the image an edit starts from: Bytes or URL, not both.
type Base struct {
	Bytes []byte
	// Mime is used only when Bytes do not show their own type: fal rejects a
	// declared type that does not match the bytes.
	Mime string
	// URL must be one fal can fetch from the internet.
	URL string
	// Width and Height of the image; 0 reads them from Bytes. Unknown (a URL
	// without them), the edit is square unless the request names a shape and
	// the base is billed as one megapixel.
	Width, Height int
}

// Image is a generated picture at fal.
type Image struct {
	// URL serves the picture, without a key; Fetch downloads it. fal deletes
	// its files after a while: fetch it soon.
	URL  string
	Mime string
	// Width and Height are the size asked of fal, or the size fal reports.
	Width, Height int
	Model         string
	RequestID     string
	// CostNanoUSD is what fal bills for the call, from its published prices
	// (see Cost). Valid only when Priced: an unknown model has no price,
	// never a made-up zero.
	CostNanoUSD int64
	Priced      bool
}

// Generate submits the request to fal's queue, polls it to completion and
// reads the result. An error after the submit is a *RequestError: fal may
// still render and bill that request.
func (c *Client) Generate(ctx context.Context, req Request) (Image, error) {
	job, err := c.prepare(req)
	if err != nil {
		return Image{}, err
	}
	submitted, err := c.submit(ctx, job)
	if err != nil {
		return Image{}, err
	}
	img, err := c.await(ctx, job, submitted)
	if err != nil {
		return Image{}, &RequestError{RequestID: submitted.RequestID, Err: err}
	}
	return img, nil
}

// await sees a submitted request through to its image.
func (c *Client) await(ctx context.Context, job job, submitted submitResponse) (Image, error) {
	status, err := c.poll(ctx, submitted.StatusURL)
	if err != nil {
		return Image{}, err
	}
	responseURL := strings.TrimSpace(status.ResponseURL)
	if responseURL == "" {
		responseURL = strings.TrimSpace(submitted.ResponseURL)
	}
	if responseURL == "" {
		return Image{}, errors.New("fal result did not include a response URL")
	}
	result, err := c.result(ctx, responseURL)
	if err != nil {
		return Image{}, err
	}
	// With the safety checker on (see submit) a flagged picture comes back
	// as a black frame: an error, not a blank image.
	if len(result.HasNSFWConcepts) > 0 && result.HasNSFWConcepts[0] {
		return Image{}, fmt.Errorf("fal blocked the generated image; try a different prompt: %w", ErrModerated)
	}
	if len(result.Images) == 0 || strings.TrimSpace(result.Images[0].URL) == "" {
		return Image{}, errors.New("fal result did not include an image URL")
	}
	got := result.Images[0]
	img := Image{
		URL:       strings.TrimSpace(got.URL),
		Mime:      "image/" + job.format,
		Width:     job.width,
		Height:    job.height,
		Model:     job.model,
		RequestID: submitted.RequestID,
	}
	if ct := strings.TrimSpace(strings.Split(got.ContentType, ";")[0]); strings.HasPrefix(ct, "image/") {
		img.Mime = ct
	}
	if got.Width > 0 && got.Height > 0 {
		img.Width, img.Height = got.Width, got.Height
	}
	// Priced by the size asked for: that is what fal's rates are stated in.
	img.CostNanoUSD, img.Priced = Cost(job.model, job.width, job.height, job.inputs...)
	return img, nil
}

// Fetch downloads a generated image (Image.URL) and returns its bytes and
// MIME type. The key is not sent: fal's files are served by another host. An
// image over MaxImageBytes is an error, and so is a URL or a redirect that
// leads to an address that is not public (loopback, LAN, link-local).
func (c *Client) Fetch(ctx context.Context, imageURL string) ([]byte, string, error) {
	u, err := url.Parse(imageURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", errors.New("fal: image URL must be http or https")
	}
	// Covers the body too: a file host that stalls mid-download must not
	// hold the caller.
	ctx, cancel := context.WithTimeout(ctx, c.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.files.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fal: image download failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("fal: image download failed: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxImage+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(body)) > c.maxImage {
		return nil, "", fmt.Errorf("fal: image is larger than %d MiB", c.maxImage>>20)
	}
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if !strings.HasPrefix(mime, "image/") {
		mime = strings.Split(http.DetectContentType(body), ";")[0]
	}
	return body, mime, nil
}

// job is a validated request: what goes to fal and what prices it.
type job struct {
	model, prompt, format string
	width, height         int
	seed                  *int64
	// baseURL is the image to edit as fal takes it (a URL or a data URI),
	// empty for a new picture.
	baseURL string
	inputs  [][2]int
}

func (c *Client) prepare(req Request) (job, error) {
	j := job{
		model:  strings.Trim(strings.TrimSpace(req.Model), "/"),
		prompt: strings.TrimSpace(req.Prompt),
		format: strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.Format), ".")),
		seed:   req.Seed,
	}
	if j.model == "" {
		j.model = ModelFlux2Pro
	}
	if j.prompt == "" {
		return job{}, errors.New("fal: prompt is required")
	}
	if utf8.RuneCountInString(j.prompt) > MaxPromptRunes {
		return job{}, fmt.Errorf("fal: prompt must be at most %d characters", MaxPromptRunes)
	}
	switch j.format {
	case "":
		j.format = "png"
	case "jpg":
		j.format = "jpeg"
	case "png", "jpeg":
	default:
		return job{}, errors.New("fal: format must be png or jpeg")
	}
	var aspect float64
	if ratio := strings.TrimSpace(req.AspectRatio); ratio != "" {
		var ok bool
		if aspect, ok = ParseAspect(ratio); !ok {
			return job{}, errAspect
		}
	}
	if req.Base != nil {
		baseURL, w, h, err := baseImage(*req.Base)
		if err != nil {
			return job{}, err
		}
		j.baseURL, j.inputs = baseURL, [][2]int{{w, h}}
		// An edit keeps its base's shape unless the call names one, by a
		// ratio or by both sides: a wide photo must not come back square,
		// and one side alone completes from the base.
		if aspect == 0 && (req.Width == 0 || req.Height == 0) && w > 0 && h > 0 {
			aspect = clampAspect(float64(w) / float64(h))
		}
	}
	var err error
	if j.width, j.height, err = resolveSize(j.model, aspect, req.Width, req.Height); err != nil {
		return job{}, err
	}
	return j, nil
}

// baseImage is the base as fal takes it, and its size (0, 0 when unknown).
func baseImage(b Base) (string, int, int, error) {
	link := strings.TrimSpace(b.URL)
	switch {
	case len(b.Bytes) > 0 && link != "":
		return "", 0, 0, errors.New("fal: base image takes bytes or a URL, not both")
	case len(b.Bytes) == 0 && link == "":
		return "", 0, 0, errors.New("fal: base image is empty")
	case len(b.Bytes) > MaxBaseBytes:
		return "", 0, 0, fmt.Errorf("fal: base image is larger than %d MiB", MaxBaseBytes>>20)
	}
	w, h := b.Width, b.Height
	if link != "" {
		if u, err := url.Parse(link); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", 0, 0, errors.New("fal: base image URL must be http or https")
		}
		if w <= 0 || h <= 0 {
			w, h = 0, 0
		}
		return link, w, h, nil
	}
	if w <= 0 || h <= 0 {
		w, h = dimensions(b.Bytes)
	}
	// The type is read from the bytes themselves: fal rejects a declared
	// type that does not match.
	mime := strings.Split(http.DetectContentType(b.Bytes), ";")[0]
	if !strings.HasPrefix(mime, "image/") {
		mime = strings.TrimSpace(strings.Split(b.Mime, ";")[0])
	}
	if !strings.HasPrefix(mime, "image/") {
		mime = "image/png"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b.Bytes), w, h, nil
}

// isGPTImage reports whether model is OpenAI's GPT Image on fal, which takes
// other parameters than FLUX.2.
func isGPTImage(model string) bool {
	return strings.HasPrefix(model, "openai/gpt-image")
}

type submitResponse struct {
	RequestID   string `json:"request_id"`
	StatusURL   string `json:"status_url"`
	ResponseURL string `json:"response_url"`
}

type statusResponse struct {
	Status      string `json:"status"`
	ResponseURL string `json:"response_url"`
	// Error is a plain string on some fal endpoints and an object on others.
	Error     json.RawMessage `json:"error"`
	ErrorType string          `json:"error_type"`
}

type resultResponse struct {
	Images []struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
	} `json:"images"`
	HasNSFWConcepts []bool `json:"has_nsfw_concepts"`
}

func (c *Client) submit(ctx context.Context, j job) (submitResponse, error) {
	payload := map[string]any{
		"prompt":        j.prompt,
		"image_size":    map[string]int{"width": j.width, "height": j.height},
		"output_format": j.format,
		// Moderation is asked as far open as fal allows. Turning the checker
		// off needs an account authorization; without it the request is
		// checked anyway, which Generate reads from has_nsfw_concepts.
		"enable_safety_checker": false,
	}
	if isGPTImage(j.model) {
		// No seed, no safety_tolerance on GPT Image.
		payload["quality"] = gptImageQuality
	} else {
		payload["safety_tolerance"] = maxSafetyTolerance
		if j.seed != nil {
			payload["seed"] = *j.seed
		}
	}
	// fal model ids are paths ("fal-ai/flux-2-pro"), joined as they are;
	// editing is the model's "/edit" endpoint.
	endpoint := c.baseURL + "/" + j.model
	if j.baseURL != "" {
		payload["image_urls"] = []string{j.baseURL}
		endpoint += "/edit"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return submitResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.submitTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return submitResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	var out submitResponse
	if err := c.do(req, "submit", &out); err != nil {
		return submitResponse{}, err
	}
	if out.RequestID == "" || out.StatusURL == "" {
		return submitResponse{}, errors.New("fal submit response missing request_id or status_url")
	}
	return out, nil
}

func (c *Client) poll(ctx context.Context, statusURL string) (statusResponse, error) {
	timeout := c.pollTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = pollBudget(timeout, time.Until(deadline))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()
	// last is the transient failure of the latest poll, nil after an answer.
	var last error
	for {
		var status statusResponse
		err := c.attempt(ctx, statusURL, "poll", &status)
		switch {
		case err != nil && ctx.Err() != nil:
			return statusResponse{}, pollContextError(ctx.Err(), last)
		case transient(err):
			// fal goes on rendering and billing: one lost poll must not
			// lose the picture. Polled again until the deadline.
			last = err
		case err != nil:
			return statusResponse{}, err
		default:
			last = nil
			if err := statusError(status); err != nil {
				return statusResponse{}, err
			}
			switch strings.ToUpper(strings.TrimSpace(status.Status)) {
			case "COMPLETED", "OK":
				return status, nil
			case "IN_QUEUE", "IN_PROGRESS":
			default:
				return statusResponse{}, fmt.Errorf("fal returned an unexpected status: %.100s", status.Status)
			}
		}
		select {
		case <-ctx.Done():
			return statusResponse{}, pollContextError(ctx.Err(), last)
		case <-ticker.C:
		}
	}
}

// pollBudget is how long to poll with left until the caller's deadline: early
// enough an end to read the result and download the picture, since polled to
// the last second, an image fal billed is lost.
func pollBudget(timeout, left time.Duration) time.Duration {
	return min(timeout, left-min(resultReserve, left/2))
}

// pollContextError names why polling ended; last is the transient failure
// that was still being retried, if any.
func pollContextError(err, last error) error {
	what := "timed out"
	if errors.Is(err, context.Canceled) {
		what = "canceled"
	}
	if last != nil {
		return fmt.Errorf("fal generation %s: %w (last poll: %w)", what, err, last)
	}
	return fmt.Errorf("fal generation %s: %w", what, err)
}

// result reads the finished request's result document, repeating a transient
// failure until the result timeout: the picture is rendered and billed.
func (c *Client) result(ctx context.Context, responseURL string) (resultResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.resultTimeout)
	defer cancel()
	for {
		var out resultResponse
		err := c.attempt(ctx, responseURL, "result", &out)
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			return resultResponse{}, fmt.Errorf("fal result not read: %w (last try: %w)", ctx.Err(), err)
		}
		if !transient(err) {
			return resultResponse{}, err
		}
		pause := time.NewTimer(c.pollInterval)
		select {
		case <-ctx.Done():
			pause.Stop()
			return resultResponse{}, fmt.Errorf("fal result not read: %w (last try: %w)", ctx.Err(), err)
		case <-pause.C:
		}
	}
}

// attempt is one read of a queue document, bounded on its own: a request
// that hangs must leave time for the next try.
func (c *Client) attempt(ctx context.Context, endpoint, stage string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	return c.getJSON(ctx, endpoint, stage, out)
}

// getJSON reads one of fal's queue documents. Their URLs come from fal's
// replies, never built here, so before the key is attached the URL must sit
// on the base host: a reply pointing elsewhere would walk off with the key.
func (c *Client) getJSON(ctx context.Context, endpoint, stage string, out any) error {
	if err := c.sameHostAsBase(endpoint); err != nil {
		return fmt.Errorf("fal %s: %w", stage, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	return c.do(req, stage, out)
}

// do sends an authenticated request to the queue and decodes its JSON reply.
func (c *Client) do(req *http.Request, stage string, out any) error {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Key "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("fal %s: %w", stage, &transportError{err})
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
		return httpError(stage, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return fmt.Errorf("fal %s: %w", stage, &transportError{err})
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("fal %s reply unreadable: %w", stage, err)
	}
	return nil
}

func (c *Client) sameHostAsBase(endpoint string) error {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return errors.New("invalid base url")
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("invalid queue url")
	}
	if !strings.EqualFold(target.Scheme, base.Scheme) || !strings.EqualFold(target.Host, base.Host) {
		return fmt.Errorf("refusing to send the key to host %q (base is %q)", target.Host, base.Host)
	}
	return nil
}

// isContentPolicy reports whether a fragment of a fal error describes a
// moderation refusal. fal has no status of its own for one, so it is
// recognised by name wherever it surfaces.
func isContentPolicy(text string) bool {
	lowered := strings.ToLower(text)
	return strings.Contains(lowered, "content_policy") ||
		strings.Contains(lowered, "content policy") ||
		strings.Contains(lowered, "moderat")
}

func promptBlocked() error {
	return fmt.Errorf("fal blocked the prompt (content policy); revise the prompt and try again: %w", ErrModerated)
}

// httpError turns a non-2xx queue answer into an error. A moderation refusal
// can arrive here and not on the status document, as a 422 whose body carries
// a content_policy_violation type; body is the whole reply, since a cut one
// would not parse and be judged by the echoed prompt.
func httpError(stage string, status int, body string) error {
	if isContentPolicyBody(body) {
		return promptBlocked()
	}
	return &HTTPError{Stage: stage, Status: status, Body: strings.ToValidUTF8(body[:min(len(body), 4096)], "")}
}

// isContentPolicyBody recognises a refusal in an HTTP error body. fal echoes
// the rejected input back in these bodies, prompt included, so matching the
// raw text would report a plain validation failure as a refusal whenever the
// prompt held one of the words. The structured detail entries are matched,
// the raw text only when the body is not in that shape.
func isContentPolicyBody(body string) bool {
	var parsed struct {
		Detail []struct {
			Type    string `json:"type"`
			Message string `json:"msg"`
		} `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || len(parsed.Detail) == 0 {
		return isContentPolicy(body)
	}
	for _, entry := range parsed.Detail {
		if isContentPolicy(entry.Type) || isContentPolicy(entry.Message) {
			return true
		}
	}
	return false
}

// statusError is the error a queue status document reports, nil for none.
func statusError(status statusResponse) error {
	errType := strings.TrimSpace(status.ErrorType)
	detail := errorDetail(status.Error)
	if errType == "" && detail == "" {
		return nil
	}
	if isContentPolicy(errType) || isContentPolicy(detail) {
		return promptBlocked()
	}
	if detail == "" {
		detail = errType
	}
	return fmt.Errorf("fal generation failed: %.500s", detail)
}

// errorDetail renders the status document's error field as one line: the
// string form unwrapped, anything else as its raw JSON.
func errorDetail(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	return trimmed
}
