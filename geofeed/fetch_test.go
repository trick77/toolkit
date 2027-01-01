package geofeed

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
	body("/page-with-address", []byte("<html><body>\nYour IP:\n203.0.113.5\n</body></html>"))
	body("/feed-in-page", []byte("<html><pre>\n10.0.0.0/24,DE\n</pre></html>"))
	body("/limit.csv", []byte(big[:maxBytes]))
	body("/big.csv", []byte(big))
	body("/big.csv.gz", bigGz)
	body("/empty.csv", nil)
	body("/page", []byte("<html><body>Checking your browser</body></html>\n"))
	status("/404", http.StatusNotFound)
	status("/410", http.StatusGone)
	status("/403", http.StatusForbidden)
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
		{path: "/page-with-address", says: "no geofeed file"},
		{path: "/feed-in-page", want: "<html><pre>\n10.0.0.0/24,DE\n</pre></html>"},
		{path: "/limit.csv", want: big[:maxBytes]},
		{path: "/big.csv", says: "larger than"},
		{path: "/big.csv.gz", says: "larger than"},
		{path: "/empty.csv", is: ErrEmpty},
		{path: "/404", is: ErrGone},
		{path: "/410", is: ErrGone},
		{path: "/403", says: "HTTP 403"},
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

// The production transports refuse the local test server: its address is loopback.
func TestFetch_refusesLoopback(t *testing.T) {
	srv, _ := testServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("request served") }))
	for _, keepAlive := range []bool{false, true} {
		c := &Client{KeepAlive: keepAlive, anyPort: true}
		tr, ok := c.roundTripper().(*http.Transport)
		if !ok || tr.DisableKeepAlives == keepAlive || tr.ForceAttemptHTTP2 == keepAlive || (tr.Protocols != nil) != keepAlive {
			t.Errorf("KeepAlive %v: wrong transport %+v", keepAlive, tr)
		}
		if _, err := c.Fetch(guarded(t), srv.URL+"/feed.csv"); err == nil || !strings.Contains(err.Error(), "non-public") {
			t.Errorf("KeepAlive %v: err %v, want a refused address", keepAlive, err)
		}
	}
}

// localClient has the production transport but for what keeps it from srv. The idle timeout would be wall time.
func localClient(t *testing.T, srv *httptest.Server, keepAlive bool) *Client {
	t.Helper()
	tr := newTransport(keepAlive)
	tr.DialContext = nil
	tr.IdleConnTimeout = 0
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	t.Cleanup(tr.CloseIdleConnections)
	return &Client{KeepAlive: keepAlive, transport: tr, anyPort: true}
}

// After a 101 net/http leaves the connection to the caller: no timeout ends a read from it.
func TestFetch_switchingProtocols(t *testing.T) {
	srv, _ := testServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		_, _ = io.Copy(io.Discard, conn) // until the client hangs up
	}))
	c := localClient(t, srv, true)
	ctx := guarded(t)
	done := make(chan error, 1)
	go func() {
		_, err := c.Fetch(ctx, srv.URL+"/feed.csv")
		done <- err
	}()
	select {
	case err := <-done:
		var status *StatusError
		if !errors.As(err, &status) || status.Code != http.StatusSwitchingProtocols {
			t.Errorf("err %v, want HTTP 101", err)
		}
	case <-time.After(hangGuard):
		t.Fatal("Fetch hangs on the connection of a 101")
	}
}

// A server may drop a connection just as the next request goes out on it.
func TestFetch_droppedConnection(t *testing.T) {
	type connKey struct{}
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("%s, want HTTP/1.1", r.Proto)
		}
		if calls.Add(1) == 2 {
			_ = r.Context().Value(connKey{}).(net.Conn).Close()
			return
		}
		_, _ = io.WriteString(w, entry)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, connKey{}, conn)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	c := localClient(t, srv, true)
	for i := range 3 {
		if _, err := c.Fetch(guarded(t), srv.URL+"/feed.csv"); err != nil {
			t.Errorf("fetch %d: %v", i+1, err)
		}
	}
	if got := calls.Load(); got != 4 {
		t.Errorf("%d requests, want 4: three and the retried one", got)
	}
}

func TestFetch_connections(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok.csv", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("%s, want HTTP/1.1: HTTP/2 needs no EOF to go on", r.Proto)
		}
		_, _ = io.WriteString(w, entry)
	})
	mux.HandleFunc("/bad.csv.gz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "\x1f\x8b"+strings.Repeat("x", 20<<10)) // fails on the header, the rest stays unread
	})
	paths := []string{"/ok.csv", "/404", "/ok.csv", "/bad.csv.gz", "/ok.csv"}
	for keepAlive, want := range map[bool]int32{false: int32(len(paths)), true: 1} {
		var conns atomic.Int32
		srv := httptest.NewUnstartedServer(mux)
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		c := localClient(t, srv, keepAlive)
		for _, p := range paths {
			if _, err := c.Fetch(guarded(t), srv.URL+p); (err == nil) != (p == "/ok.csv") || p == "/404" && !errors.Is(err, ErrGone) {
				t.Errorf("KeepAlive %v, %s: err %v", keepAlive, p, err)
			}
		}
		if got := conns.Load(); got != want {
			t.Errorf("KeepAlive %v: %d connections, want %d", keepAlive, got, want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stallingBody yields n bytes and then nothing until its request ends.
type stallingBody struct {
	ctx     context.Context
	n, read int
}

func (b *stallingBody) Read(p []byte) (int, error) {
	if b.read == b.n {
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	n := min(len(p), b.n-b.read)
	b.read += n
	return n, nil
}

func (b *stallingBody) Close() error { return nil }

func TestFetch_drainIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keepAlive bool
		size      int
		read      int
		took      time.Duration
	}{
		{"off", false, 10, 0, 0},
		{"slow", true, 10, 10, drainLimit},
		{"long", true, maxBytes, drainBytes, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var body *stallingBody
				c := &Client{KeepAlive: tc.keepAlive, transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body = &stallingBody{ctx: r.Context(), n: tc.size}
					return &http.Response{StatusCode: http.StatusNotFound, Body: body, Request: r}, nil
				})}
				start := time.Now()
				if _, err := c.Fetch(t.Context(), "https://geofeed.example/feed.csv"); !errors.Is(err, ErrGone) {
					t.Errorf("err %v, want gone", err)
				}
				if took := time.Since(start); body.read != tc.read || took != tc.took {
					t.Errorf("read %d bytes in %v, want %d in %v", body.read, took, tc.read, tc.took)
				}
			})
		})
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
		"\ufeff \n\ufeff<Error/>": true, "Notice\n<!DOCTYPE html>": true, "Notice: x 1.2.3.4\n<HTML>": true,
		"": false, entry: false, "# <feed>\n" + entry: false,
	} {
		if got := isMarkup([]byte(body)); got != want {
			t.Errorf("%q: %v", body, got)
		}
	}
}
