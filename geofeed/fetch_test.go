package geofeed

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// hangGuard only ends a hung test.
const hangGuard = 30 * time.Second

func guarded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hangGuard)
	t.Cleanup(cancel)
	return ctx
}

const entry = "10.0.0.0/24,DE\n"

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// testServer serves mux over TLS; the client reaches it past the address guard and on its port.
func testServer(t *testing.T, h http.Handler) (*httptest.Server, *Client) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv, &Client{UserAgent: "test/1", transport: srv.Client().Transport, anyPort: true}
}

func TestFetch(t *testing.T) {
	gz := gzipped(t, entry)
	big := entry + strings.Repeat("#", maxBytes)
	bigGz := gzipped(t, big)
	mux := http.NewServeMux()
	body := func(path string, b []byte) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b) })
	}
	status := func(path string, code int) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
	}
	body("/ok.csv", []byte(entry))
	body("/feed.csv.GZ", gz)
	mux.HandleFunc("/labelled.csv.gz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz)
	})
	body("/cut.csv.gz", gz[:len(gz)-9])
	body("/plain.csv.gz", []byte(entry))
	body("/blob/1", gz)
	mux.HandleFunc("/moved.csv.gz", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/blob/1", http.StatusFound)
	})
	body("/comment-per-line.csv", []byte("10.0.0.0/24,DE # office\n"))
	body("/old-mac.csv", []byte("# my feed\r"+strings.Repeat("10.0.0.0/24,DE,,,\r", 100)))
	body("/page-with-address", []byte("<html><body>\nYour IP:\n203.0.113.5\n</body></html>"))
	body("/feed-in-page", []byte("<html><pre>\n10.0.0.0/24,DE\n</pre></html>"))
	body("/blocked.json", []byte(`{"error":"country_blocked","message":"not available in your country","ip":"1.2.3.4"}`))
	body("/limit.csv", []byte(big[:maxBytes]))
	body("/big.csv", []byte(big))
	body("/big.csv.gz", bigGz)
	body("/empty.csv", nil)
	body("/comments.csv", []byte("# prefix,country_code,region_code,city,postal\n"))
	body("/page", []byte("<html><body>Checking your browser</body></html>\n"))
	status("/404", http.StatusNotFound)
	status("/410", http.StatusGone)
	status("/403", http.StatusForbidden)
	status("/503", http.StatusServiceUnavailable)
	mux.HandleFunc("/to-http", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://plain.example/ok.csv", http.StatusFound)
	})
	for i := range 4 { // /hop3 redirects three times before /ok.csv, /hop4 four
		mux.HandleFunc(fmt.Sprintf("/hop%d", i+1), func(w http.ResponseWriter, r *http.Request) {
			next := "/ok.csv"
			if i > 0 {
				next = fmt.Sprintf("/hop%d", i)
			}
			http.Redirect(w, r, next, http.StatusFound)
		})
	}
	srv, c := testServer(t, mux)

	for _, tc := range []struct {
		path string
		want string // the body
		is   error  // the error, ...
		says string // ... or a part of its text: an error that is neither ErrGone nor ErrEmpty
	}{
		{path: "/ok.csv", want: entry},
		{path: "/hop3", want: entry},
		{path: "/hop4", says: "more than 3 redirects"},
		{path: "/to-http", says: `scheme "http" refused`},
		{path: "/feed.csv.GZ", want: entry},
		{path: "/labelled.csv.gz", want: entry},
		{path: "/cut.csv.gz", says: "unexpected EOF"},
		{path: "/plain.csv.gz", want: entry},
		{path: "/moved.csv.gz", want: entry},
		{path: "/comment-per-line.csv", want: "10.0.0.0/24,DE # office\n"},
		{path: "/old-mac.csv", want: "# my feed\r" + strings.Repeat("10.0.0.0/24,DE,,,\r", 100)},
		{path: "/page-with-address", says: "no geofeed file"},
		{path: "/feed-in-page", want: "<html><pre>\n10.0.0.0/24,DE\n</pre></html>"},
		{path: "/blocked.json", says: "no geofeed file"},
		{path: "/limit.csv", want: big[:maxBytes]},
		{path: "/big.csv", says: "larger than"},
		{path: "/big.csv.gz", says: "larger than"},
		{path: "/empty.csv", is: ErrEmpty},
		{path: "/comments.csv", is: ErrEmpty},
		{path: "/404", is: ErrGone},
		{path: "/410", is: ErrGone},
		{path: "/403", says: "HTTP 403"},
		{path: "/503", says: "HTTP 503"},
		{path: "/page", says: "no geofeed file"},
	} {
		b, err := c.Fetch(guarded(t), srv.URL+tc.path)
		switch {
		case tc.is != nil:
			if !errors.Is(err, tc.is) {
				t.Errorf("%s: err %v, want %v", tc.path, err, tc.is)
			}
		case tc.says != "":
			if err == nil || !strings.Contains(err.Error(), tc.says) || errors.Is(err, ErrGone) || errors.Is(err, ErrEmpty) {
				t.Errorf("%s: err %v, want %q", tc.path, err, tc.says)
			}
		case err != nil || string(b) != tc.want:
			t.Errorf("%s: %d bytes, err %v; want %d bytes", tc.path, len(b), err, len(tc.want))
		}
	}
}

// One request per Fetch, also after a 429: retrying a host that asks for less only prolongs it.
func TestFetch_rateLimited(t *testing.T) {
	var calls atomic.Int32
	srv, c := testServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if ua := r.UserAgent(); ua != "test/1" {
			t.Errorf("User-Agent %q", ua)
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	_, err := c.Fetch(guarded(t), srv.URL+"/feed.csv")
	var status *StatusError
	if !errors.As(err, &status) || *status != (StatusError{429, 7 * time.Second}) || errors.Is(err, ErrGone) || calls.Load() != 1 {
		t.Errorf("err %+v after %d requests, want HTTP 429 with 7 s after 1", err, calls.Load())
	}
}

// Without an entry the body comes along: a caller may know the format better.
func TestFetch_bodyWithoutEntry(t *testing.T) {
	for body, want := range map[string]error{"# none yet\n": ErrEmpty, "1.2.3.0/24;NL\n": ErrNoFeed} {
		srv, c := testServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
		if b, err := c.Fetch(guarded(t), srv.URL+"/feed.csv"); string(b) != body || !errors.Is(err, want) {
			t.Errorf("%q: got %q, err %v, want %v", body, b, err, want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // a still clock
		for h, want := range map[string]time.Duration{
			"": 0, "120": 2 * time.Minute, " 5 ": 5 * time.Second, "0": 0, "-3": 0, "soon": 0, "99999999999999999999": 0,
			time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat): 90 * time.Second,
			time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat):       0,
		} {
			if got := retryAfter(h); got != want {
				t.Errorf("%q: %v, want %v", h, got, want)
			}
		}
	})
}

func TestFetch_endsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(guarded(t))
	srv, c := testServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	if _, err := c.Fetch(ctx, srv.URL+"/feed.csv"); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want canceled", err)
	}
}

// The production transport refuses the local test server: its address is loopback.
func TestFetch_refusesLoopback(t *testing.T) {
	srv, _ := testServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("request served") }))
	c := &Client{anyPort: true}
	if _, err := c.Fetch(guarded(t), srv.URL+"/feed.csv"); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("err %v, want a refused address", err)
	}
}

func TestFetch_refusesURL(t *testing.T) {
	c := &Client{transport: http.NewFileTransport(http.Dir(t.TempDir()))}
	for _, u := range []string{"http://geofeed.example/feed.csv", "https://geofeed.example:8443/f.csv", "://"} {
		if _, err := c.Fetch(guarded(t), u); err == nil || errors.Is(err, ErrGone) {
			t.Errorf("%s: err %v, want refused before any request", u, err)
		}
	}
}

func TestCheckURL(t *testing.T) {
	c := &Client{}
	for raw, ok := range map[string]bool{
		"https://geofeed.example/feed.csv":     true,
		"https://geofeed.example:443/feed.csv": true,
		"https://geofeed.example:8443/f.csv":   false,
		"http://geofeed.example/feed.csv":      false,
		"https://user:pw@geofeed.example/f":    false,
		"https:///feed.csv":                    false,
	} {
		p, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.checkURL(p) == nil; got != ok {
			t.Errorf("%s: accepted %v, want %v", raw, got, ok)
		}
	}
}

// Wrongly empty costs a caller a live feed, wrongly not empty only time: in doubt false.
func TestIsEmptyFeed(t *testing.T) {
	for body, want := range map[string]bool{
		"": true, "# x\n": true, "# x\r# y\r": true, ",,,,\r\n": true, "prefix,country_code\n": true,
		"\ufeff\"prefix\";\"Country Code\"\r\n\r\n": true, "# 1.2.3.0/24,DE\n": true, "ip_prefix,alpha2code,region\n# x\n": true,
		"404 page not found\n": false, "Access denied, your country is not allowed": false, "country": false,
		`{"error":"not found"}`: false, `{"error":"x","message":"not in your country","code":403}`: false,
		"1.2.3.4 is blocked": false, "Your IP 1.2.3.4, is blocked": false, "2a01:4f8::1 is blocked": false,
		"prefix;country\n1.2.3.0/24;NL\n": false, "1.2.3.0 - 1.2.3.255,GB\n": false, `[{"prefix":"1.2.3.0/24"}]`: false,
		"# x\n" + strings.Repeat("x", maxLine+1): false, "PK\x03\x04\x00": false, "%PDF-1.7": false,
	} {
		if got := isEmptyFeed([]byte(body)); got != want {
			t.Errorf("%q: %v", body, got)
		}
	}
}

func TestIsMarkup(t *testing.T) {
	for body, want := range map[string]bool{
		"\ufeff \n\ufeff<!DOCTYPE html>1.2.3.4": true, "<Error/>": true, "Notice: x 1.2.3.4\n<HTML>": true,
		"": false, entry: false, "# <feed>\n" + entry: false,
	} {
		if got := isMarkup([]byte(body)); got != want {
			t.Errorf("%q: %v", body, got)
		}
	}
}
