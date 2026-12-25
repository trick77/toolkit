package tavily

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "test-key"

// fake is Tavily's /search: it keeps the last request and answers with status
// and body.
type fake struct {
	srv    *httptest.Server
	status int
	body   string

	mu   sync.Mutex
	hits int
	auth string
	got  map[string]any
}

func newFake(t *testing.T, status int, body string) *fake {
	t.Helper()
	f := &fake{status: status, body: body}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /search", func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		_ = json.NewDecoder(r.Body).Decode(&got)
		f.mu.Lock()
		f.hits++
		f.auth, f.got = r.Header.Get("Authorization"), got
		f.mu.Unlock()
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) client() *Client {
	return New(testKey, WithBaseURL(f.srv.URL+"/"))
}

func (f *fake) request() (int, string, map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits, f.auth, f.got
}

func TestSearch(t *testing.T) {
	f := newFake(t, http.StatusOK, `{"query":"go","results":[
		{"title":" Go ","url":" https://go.dev ","content":" The Go language. ","score":0.91,"published_date":"2026-01-02"},
		{"title":"no link","url":" ","content":"dropped","score":0.5},
		{"title":"Tour","url":"https://go.dev/tour","content":"A tour.","score":0.4}]}`)
	got, err := f.client().Search(context.Background(), Query{
		Text: "  go language ", MaxResults: 3, Depth: DepthAdvanced, Topic: "News", TimeRange: "week",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []Result{
		{Title: "Go", URL: "https://go.dev", Content: "The Go language.", Score: 0.91, PublishedDate: "2026-01-02"},
		{Title: "Tour", URL: "https://go.dev/tour", Content: "A tour.", Score: 0.4},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("results = %+v, want %+v", got, want)
	}
	_, auth, req := f.request()
	if auth != "Bearer "+testKey {
		t.Errorf("Authorization = %q", auth)
	}
	wantReq := map[string]any{
		"query": "go language", "max_results": float64(3), "search_depth": "advanced", "topic": "news", "time_range": "week",
	}
	if !reflect.DeepEqual(req, wantReq) {
		t.Errorf("request = %v, want %v", req, wantReq)
	}
}

func TestSearchMaxResults(t *testing.T) {
	for _, tc := range []struct{ asked, sent int }{{0, DefaultMaxResults}, {1, 1}, {MaxResults + 5, MaxResults}} {
		f := newFake(t, http.StatusOK, `{"results":[]}`)
		got, err := f.client().Search(context.Background(), Query{Text: "x", MaxResults: tc.asked})
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || len(got) != 0 {
			t.Errorf("no hits = %#v, want an empty list", got)
		}
		_, _, req := f.request()
		// Nothing optional goes out unset: Tavily's defaults stay Tavily's.
		if want := map[string]any{"query": "x", "max_results": float64(tc.sent)}; !reflect.DeepEqual(req, want) {
			t.Errorf("asked %d: request = %v, want %v", tc.asked, req, want)
		}
	}
}

// A query out of the contract costs no credit.
func TestSearchRejectsBadQueries(t *testing.T) {
	f := newFake(t, http.StatusOK, `{"results":[]}`)
	for name, q := range map[string]Query{
		"no text":      {Text: "  "},
		"negative max": {Text: "x", MaxResults: -1},
		"depth":        {Text: "x", Depth: "deep"},
		"topic":        {Text: "x", Topic: "finance"},
		"time range":   {Text: "x", TimeRange: "decade"},
	} {
		if _, err := f.client().Search(context.Background(), q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if hits, _, _ := f.request(); hits != 0 {
		t.Errorf("%d refused queries reached Tavily", hits)
	}
}

func TestSearchErrors(t *testing.T) {
	long := strings.Repeat("x", 500)
	for _, tc := range []struct {
		status int
		is     error
	}{
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrUnauthorized},
		{http.StatusTooManyRequests, ErrLimit},
		{432, ErrLimit},
		{433, ErrLimit},
		{http.StatusInternalServerError, nil},
	} {
		f := newFake(t, tc.status, long)
		_, err := f.client().Search(context.Background(), Query{Text: "x"})
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != tc.status {
			t.Fatalf("status %d: err = %v", tc.status, err)
		}
		// The reply may echo the request: only its start is kept.
		if len(apiErr.Body) != 200 {
			t.Errorf("status %d: body of %d bytes", tc.status, len(apiErr.Body))
		}
		if tc.is != nil && !errors.Is(err, tc.is) {
			t.Errorf("status %d: err is not %v", tc.status, tc.is)
		}
		if tc.is == nil && (errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrLimit)) {
			t.Errorf("status %d: mapped to a sentinel", tc.status)
		}
		if strings.Contains(err.Error(), testKey) {
			t.Errorf("status %d: the error carries the key", tc.status)
		}
	}
}

// A refusal cut mid-body is still that refusal.
func TestSearchCutErrorBodyKeepsTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "slow down")
	}))
	defer srv.Close()
	_, err := New(testKey, WithBaseURL(srv.URL)).Search(context.Background(), Query{Text: "x"})
	var apiErr *Error
	if !errors.Is(err, ErrLimit) || !errors.As(err, &apiErr) || apiErr.Body != "slow down" {
		t.Fatalf("err = %v, want ErrLimit with the body's start", err)
	}
}

func TestSearchUnreadableReplies(t *testing.T) {
	f := newFake(t, http.StatusOK, `<html>gateway</html>`)
	if _, err := f.client().Search(context.Background(), Query{Text: "x"}); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Errorf("html reply: err = %v", err)
	}

	f = newFake(t, http.StatusOK, `{"results":[{"title":"t","url":"https://example.com","content":"`+strings.Repeat("x", 4096)+`"}]}`)
	c := f.client()
	c.maxBody = 1024
	if _, err := c.Search(context.Background(), Query{Text: "x"}); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized reply: err = %v", err)
	}
}

// A server that never answers does not hold a caller whose context has no
// deadline.
func TestSearchIsBounded(t *testing.T) {
	hold := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-hold:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	// Deferred after Close, so it runs first and frees the handler.
	defer close(hold)
	_, err := New(testKey, WithBaseURL(srv.URL), WithTimeout(20*time.Millisecond)).Search(context.Background(), Query{Text: "x"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline", err)
	}
}

func TestSearchUnreachable(t *testing.T) {
	f := newFake(t, http.StatusOK, `{"results":[]}`)
	c := f.client()
	f.srv.Close()
	_, err := c.Search(context.Background(), Query{Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "unreachable") || strings.Contains(err.Error(), testKey) {
		t.Errorf("err = %v", err)
	}
}
