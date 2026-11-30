package llmwire

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A redirect is never followed by the default client: net/http forwards a
// custom key header (x-api-key) and every Config.Headers entry to wherever
// Location points, so a hostile or misconfigured endpoint would collect the
// key. The 3xx surfaces as an APIError instead.
func TestDefaultClientRefusesRedirect(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		target := jsonServer(t, http.StatusOK, `{"data":[]}`)
		origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.Path, status)
		})
		c := clientOn(t, origin.URL, Config{
			APIKey:       "sk-secret",
			APIKeyHeader: "x-api-key",
			Headers:      map[string]string{"X-Tenant-Token": "tenant-secret"},
		})
		_, _, err := c.ListModels(context.Background())
		for _, r := range target.requests() {
			if r.Header.Get("x-api-key") != "" || r.Header.Get("X-Tenant-Token") != "" {
				t.Fatalf("%d: redirect target saw the secret headers: %v", status, r.Header)
			}
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
			t.Fatalf("%d: err = %v, want an APIError with the redirect status", status, err)
		}
		// A misconfigured base URL, not a transient failure a caller retries.
		if !errors.Is(err, ErrBadRequest) || errors.Is(err, ErrUpstream) {
			t.Fatalf("%d: err = %v, want ErrBadRequest", status, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "redirect refused") {
			t.Fatalf("%d: err = %q, want it to say the redirect was refused", status, msg)
		}
		if strings.Contains(msg, "127.0.0.1") || strings.Contains(msg, "http") {
			t.Fatalf("%d: err = %q names a URL", status, msg)
		}
	}
}

// A caller's own HTTPClient keeps its redirect policy: the refusal is the
// default client's, not imposed on a client the caller built.
func TestCallerHTTPClientRedirectUntouched(t *testing.T) {
	hc := &http.Client{}
	c := New(Config{BaseURL: "http://127.0.0.1", HTTPClient: hc})
	if c.http != hc || hc.CheckRedirect != nil {
		t.Fatal("caller's HTTPClient was replaced or altered")
	}
}

// roundTripperFunc is an http.RoundTripper that is not an *http.Transport.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An application (or an instrumentation library) that wraps
// http.DefaultTransport must not make New panic. Not parallel: it swaps a
// process global.
func TestNewWithWrappedDefaultTransport(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })
	http.DefaultTransport = roundTripperFunc(orig.RoundTrip)

	c := New(Config{BaseURL: "http://127.0.0.1"})
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", c.http.Transport)
	}
	if tr.ResponseHeaderTimeout != DefaultCallTimeout+headerBackstopHeadroom {
		t.Fatalf("ResponseHeaderTimeout = %s", tr.ResponseHeaderTimeout)
	}
	if tr.Proxy == nil {
		t.Fatal("proxy from environment dropped")
	}
}
