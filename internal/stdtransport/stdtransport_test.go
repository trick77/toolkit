package stdtransport

import (
	"net/http"
	"testing"
	"time"
)

type wrapped struct{ next http.RoundTripper }

func (w wrapped) RoundTrip(r *http.Request) (*http.Response, error) { return w.next.RoundTrip(r) }

// Not parallel: both tests swap http.DefaultTransport.

func TestCloneOfStdlibDefault(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })
	def := &http.Transport{MaxIdleConns: 7} // not the fallback's 100
	http.DefaultTransport = def

	if tr := Clone(); tr == def || tr.MaxIdleConns != 7 {
		t.Fatalf("got %+v, want a copy of DefaultTransport", tr)
	}
}

func TestCloneOfWrappedDefault(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })
	http.DefaultTransport = wrapped{next: orig}

	tr := Clone()
	if tr == nil || tr.Proxy == nil || tr.DialContext == nil || !tr.ForceAttemptHTTP2 {
		t.Fatalf("fallback transport incomplete: %+v", tr)
	}
	if tr.MaxIdleConns != 100 || tr.IdleConnTimeout != 90*time.Second ||
		tr.TLSHandshakeTimeout != 10*time.Second || tr.ExpectContinueTimeout != time.Second {
		t.Fatalf("fallback transport differs from the stdlib defaults: %+v", tr)
	}
}
