package stdtransport

import (
	"net/http"
	"testing"
	"time"
)

type wrapped struct{ next http.RoundTripper }

func (w wrapped) RoundTrip(r *http.Request) (*http.Response, error) { return w.next.RoundTrip(r) }

// Not parallel: both tests read http.DefaultTransport, one swaps it.

func TestCloneOfStdlibDefault(t *testing.T) {
	def, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Skip("DefaultTransport already wrapped in this process")
	}
	tr := Clone()
	if tr == def {
		t.Fatal("Clone returned DefaultTransport itself, not a copy")
	}
	if tr.TLSHandshakeTimeout != def.TLSHandshakeTimeout || tr.MaxIdleConns != def.MaxIdleConns || tr.Proxy == nil {
		t.Fatalf("clone lost the default settings: %+v", tr)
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
