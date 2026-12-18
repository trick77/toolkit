package geofeed

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/trick77/toolkit/internal/netguard"
)

const (
	connectLimit = 10 * time.Second
	totalLimit   = 30 * time.Second
	maxBytes     = 10 << 20 // decompressed
	maxRedirects = 3
)

var errOversize = fmt.Errorf("larger than %d bytes", maxBytes)

// Client fetches geofeeds: https on port 443 of public addresses only, at most 3 redirects, 30 s and 10 MB each.
type Client struct {
	UserAgent string

	// Tests reach a local server through these; the zero value is the guarded production behaviour.
	transport http.RoundTripper
	anyPort   bool
}

// Fetch returns the body of the geofeed at url, decompressed. A response other than 200 is a *StatusError, ErrGone
// among them; ErrEmpty and ErrNoFeed come with the body, for a caller that judges it itself. Any other error is a feed
// out of reach. It tries once: the caller decides when to come back.
func (c *Client) Fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if err := c.checkURL(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	tr := c.transport
	if tr == nil {
		tr = guardedTransport
	}
	hc := &http.Client{Timeout: totalLimit, Transport: tr, CheckRedirect: c.checkRedirect}
	resp, err := hc.Do(req) //nolint:gosec // the URL passed checkURL; the dialer refuses non-public addresses
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	b, err := readBody(resp)
	if err != nil {
		return nil, err
	}
	switch {
	case hasEntry(b):
		return b, nil
	case isEmptyFeed(b):
		return b, ErrEmpty
	default:
		return b, ErrNoFeed
	}
}

// retryAfter reads the header in either form, seconds or a date (RFC 9110 §10.2.3); 0 without a usable one.
func retryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if n, err := strconv.ParseInt(h, 10, 32); err == nil {
		return max(0, time.Duration(n)*time.Second)
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}

// checkURL refuses what a geofeed URL must not be: anything but https, another port than 443, credentials.
func (c *Client) checkURL(u *url.URL) error {
	switch {
	case u.Scheme != "https":
		return fmt.Errorf("scheme %q refused", u.Scheme)
	case u.User != nil:
		return errors.New("credentials in the URL refused")
	case u.Hostname() == "":
		return errors.New("no host")
	case !c.anyPort && u.Port() != "" && u.Port() != "443":
		return fmt.Errorf("port %s refused", u.Port())
	}
	return nil
}

func (c *Client) checkRedirect(r *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects { // via holds the first request too
		return fmt.Errorf("more than %d redirects", maxRedirects)
	}
	return c.checkURL(r.URL)
}

// guardedTransport checks the address of every connection after name resolution, so redirects and DNS rebinding are
// covered. No proxy: the guard would judge the proxy's address instead of the feed's. No keep-alives: the next fetch
// is of another host.
var guardedTransport = &http.Transport{
	DialContext:         (&net.Dialer{Timeout: connectLimit, Control: netguard.Control}).DialContext,
	TLSHandshakeTimeout: connectLimit,
	TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	ForceAttemptHTTP2:   true,
	DisableKeepAlives:   true,
}

func readBody(resp *http.Response) ([]byte, error) {
	raw := bufio.NewReader(resp.Body)
	var body io.Reader = raw
	// By content, not by name: a .gz URL may redirect to one without the suffix, and the transport has unpacked a file
	// the server labelled Content-Encoding: gzip. A short body leaves its error to ReadAll.
	if magic, _ := raw.Peek(2); string(magic) == "\x1f\x8b" {
		gz, err := gzip.NewReader(raw)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}
	b, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBytes {
		return nil, errOversize
	}
	return b, nil
}

// hasEntry reports whether b holds geofeed entries. Some operators publish theirs inside an HTML page; there an entry
// must have a country, as a challenge page may print the client's address on a line of its own.
func hasEntry(b []byte) bool {
	markup := isMarkup(b)
	for e := range Parse(bytes.NewReader(b)) {
		if !markup || e.Country != "" {
			return true
		}
	}
	return false
}

// isMarkup tells an HTML or XML page. By content: servers send feeds as text/html too.
func isMarkup(b []byte) bool {
	lower := bytes.ToLower(bytes.TrimLeft(b, "\ufeff \t\r\n"))
	return bytes.HasPrefix(lower, []byte("<")) || bytes.Contains(lower, []byte("<html")) ||
		bytes.Contains(lower, []byte("<!doctype"))
}

// isEmptyFeed reports whether a file without an entry is a feed that states nothing: comments, delimiters and at most
// a header line. Any other text may be an error sent as 200 ("1.2.3.4, your country is blocked") or a format Parse
// cannot read, and neither says that the feed is empty.
func isEmptyFeed(b []byte) bool {
	r := bufio.NewReader(bytes.NewReader(b))
	for first := true; ; {
		line, ok, err := readLine(r)
		if err != nil {
			return true
		}
		line = strings.Trim(cutComment(line), "\ufeff\",; \t")
		if ok && line == "" {
			continue
		}
		if !ok || !first || !isHeader(line) {
			return false
		}
		first = false
	}
}

// isHeader reports whether a line names the country column, the one field every feed has besides the prefix.
func isHeader(line string) bool {
	fields := strings.FieldsFunc(strings.ToLower(line), func(r rune) bool { return r == ',' || r == ';' })
	if len(fields) < 2 {
		return false
	}
	for _, f := range fields {
		switch strings.NewReplacer(" ", "", "_", "", "-", "", `"`, "").Replace(f) {
		case "country", "countrycode", "alpha2code":
			return true
		}
	}
	return false
}
