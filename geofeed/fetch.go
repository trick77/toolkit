package geofeed

import (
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
	"regexp"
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

var (
	errOversize = fmt.Errorf("larger than %d bytes", maxBytes)
	errNoFeed   = errors.New("no geofeed file in the response")
)

// Client fetches geofeeds: https on port 443 of public addresses only, at most 3 redirects, 30 s and 10 MB each.
type Client struct {
	UserAgent string

	// Tests reach a local server through these; the zero value is the guarded production behaviour.
	transport http.RoundTripper
	anyPort   bool
}

// Fetch returns the body of the geofeed at url, decompressed. The error is ErrGone, ErrEmpty, or anything else for a
// feed that could not be read this time (unreachable, refused, rate limited, a page that is no geofeed). It tries
// once: the caller decides when to come back.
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
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return nil, fmt.Errorf("%w: HTTP %d", ErrGone, resp.StatusCode)
	default:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := readBody(resp)
	if err != nil {
		return nil, err
	}
	if !hasEntry(b) {
		if !isFeedFile(b) {
			return nil, errNoFeed
		}
		return nil, ErrEmpty
	}
	return b, nil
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
	var body io.Reader = resp.Body
	// Uncompressed: the server labelled the .gz file Content-Encoding: gzip and the transport has unpacked it already.
	if !resp.Uncompressed && strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".gz") {
		gz, err := gzip.NewReader(resp.Body)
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

func hasEntry(b []byte) bool {
	for range Parse(bytes.NewReader(b)) {
		return true
	}
	return false
}

// addressText is an address as a field of a list: an error text may name the client's ("1.2.3.4 is blocked"), a time
// (10:30:15) or a PHP class (DB::query).
var addressText = regexp.MustCompile(`(?i)\b\d{1,3}(\.\d{1,3}){3}("?[,;]|/\d|\s*-\s*\d)|` +
	`\b[0-9a-f]{1,4}(:[0-9a-f]{1,4})+::|\b[0-9a-f]{1,4}::/\d|\b([0-9a-f]{1,4}:){7}`)

// isFeedFile tells a feed file without an entry from what else comes as 200: a challenge page, a login form, "Not
// Found" as text or JSON, a spreadsheet. It is one when it holds nothing but comments and delimiters, names an
// address (another format) or starts with a header line. By content: servers send feeds as text/html too.
func isFeedFile(b []byte) bool {
	b = bytes.TrimLeft(b, "\ufeff \t\r\n")
	lower := bytes.ToLower(b)
	if bytes.HasPrefix(b, []byte("<")) || bytes.Contains(lower, []byte("<html")) || bytes.Contains(lower, []byte("<!doctype")) ||
		!strings.HasPrefix(http.DetectContentType(b), "text/plain") {
		return false
	}
	for line := range bytes.Lines(lower) {
		line = bytes.Trim(line, "\ufeff\",; \t\r\n")
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		return bytes.Contains(line, []byte("country")) && bytes.ContainsAny(line, ",;") || addressText.Match(lower)
	}
	return true
}
