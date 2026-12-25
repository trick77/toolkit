package applemusic

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The bundle still ships the token Apple refused: to a caller that is a
// refused developer token, whichever of the two errors names it.
func TestGet_refusedTokenStillInTheBundle(t *testing.T) {
	c, _, _ := newAPI(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	var hits atomic.Int32
	srv := player(t, jwt(issuer, now.Add(30*24*time.Hour)), &hits)
	c.Dev = &Source{BaseURL: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return now }}
	if _, err := c.Storefront(context.Background(), "u"); !errors.Is(err, ErrDevTokenRefused) || !errors.Is(err, ErrStillRefused) {
		t.Errorf("err = %v, want ErrDevTokenRefused and ErrStillRefused", err)
	}
}

func TestNetworkErrorsDoNotCarryTheQuery(t *testing.T) {
	c, _, _ := newAPI(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	for name, base := range map[string]string{"cut connection": c.BaseURL, "bad base URL": "http://host:80x"} {
		c.BaseURL = base
		_, err := c.Search(context.Background(), "ch", "secret words", SearchKinds, 5)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// net/http forwards Media-User-Token to a redirect's host.
func TestGet_refusesRedirects(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"ch"}]}`))
	}))
	t.Cleanup(other.Close)
	c, _, _ := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	})
	own := c.HTTP
	for name, hc := range map[string]*http.Client{"default client": nil, "supplied client": own} {
		c.HTTP = hc
		if _, err := c.Storefront(context.Background(), "u"); err == nil || !strings.Contains(err.Error(), "302") {
			t.Errorf("%s: err = %v, want the 302", name, err)
		}
	}
	if n := leaked.Load(); n != 0 {
		t.Errorf("%d requests reached the redirect's host", n)
	}
	if own.CheckRedirect != nil {
		t.Error("the caller's client was changed")
	}
}

func TestGet_cancelDuringTheProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, dev, _ := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == probePath {
			cancel()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, err := c.Storefront(ctx, "u"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the caller's cancel", err)
	}
	if len(dev.invalidated) != 0 {
		t.Errorf("developer token dropped: %v", dev.invalidated)
	}
}

// The status is in even when the error body is cut off: it decides, not the
// read error, or a 429 is retried like a network blip.
func TestGet_cutErrorBodyKeepsTheStatus(t *testing.T) {
	c, _, reqs := newAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"err`))
	})
	c.Tries, c.RateLimitWait = 4, 0
	_, err := c.Search(context.Background(), "ch", "x", SearchKinds, 1)
	var rl *RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second || len(*reqs) != 1 {
		t.Errorf("err = %v after %d requests, want the 429 after 1", err, len(*reqs))
	}
}

// The client's own cap cuts the same body every time: no retry.
func TestGet_oversizeReplyIsNotRetried(t *testing.T) {
	body := bytes.Repeat([]byte(" "), maxResponseBytes+1)
	c, _, reqs := newAPI(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
	c.Tries = 4
	_, err := c.Search(context.Background(), "ch", "x", SearchKinds, 1)
	if err == nil || !strings.Contains(err.Error(), "larger than") || len(*reqs) != 1 {
		t.Errorf("err = %v after %d requests, want the size named after 1", err, len(*reqs))
	}
}
