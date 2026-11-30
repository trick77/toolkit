// Package stdtransport hands out an *http.Transport with the stdlib defaults,
// for the libraries here that tune a transport of their own.
package stdtransport

import (
	"net"
	"net/http"
	"time"
)

// Clone is a fresh *http.Transport with http.DefaultTransport's settings:
// proxy from the environment, dial and TLS timeouts, connection pooling.
//
// An application or an instrumentation library may have replaced
// http.DefaultTransport with a wrapping RoundTripper. Then the assertion a
// plain Clone needs fails; this one bypasses the wrapper and builds the
// stdlib's values instead of panicking.
func Clone() *http.Transport {
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		return def.Clone()
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}
