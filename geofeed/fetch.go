package geofeed

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/trick77/toolkit/internal/netguard"
	"github.com/trick77/toolkit/internal/retryafter"
)

const (
	connectLimit = 10 * time.Second
	totalLimit   = 30 * time.Second
	maxBytes     = 10 << 20 // decompressed
	maxRedirects = 3

	// What KeepAlive reads on to save a connection.
	drainBytes = 64 << 10
	drainLimit = 2 * time.Second
)

// Client fetches geofeeds: https on port 443 of public addresses only, at most 3 redirects, 30 s and 10 MB each.
type Client struct {
	UserAgent string
	// KeepAlive reuses connections, for a caller that fetches many feeds of one host in a row, less than 5 s apart.
	// HTTP/1.1 only; net/http prints to the standard logger when a server sends bytes on an idle connection.
	KeepAlive bool

	// Tests reach a local server through these; the zero value is the guarded production behaviour.
	transport http.RoundTripper
	anyPort   bool
}

// Fetch returns the body of the geofeed at url, decompressed. A response other than 200 is a *StatusError, ErrGone
// among them; ErrEmpty and ErrNoFeed come with the body, for a caller that judges it itself. Any other error is a feed
// out of reach. It tries once: the caller decides when to come back.
func (c *Client) Fetch(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if err := c.checkURL(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	hc := &http.Client{Timeout: totalLimit, Transport: c.roundTripper(), CheckRedirect: c.checkRedirect}
	resp, err := hc.Do(req) //nolint:gosec // the URL passed checkURL; the dialer refuses non-public addresses
	if err != nil {
		return nil, err
	}
	defer func() {
		// The body of a 101 is the bare connection: no context or timeout ends a read from it.
		if c.KeepAlive && resp.StatusCode != http.StatusSwitchingProtocols {
			drain(resp.Body, cancel)
		}
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode, RetryAfter: retryafter.Parse(resp.Header.Get("Retry-After"), time.Now())}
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

// Shared by all Clients: a transport per Fetch would reuse nothing.
var (
	guardedTransport   = newTransport(false)
	keepAliveTransport = newTransport(true)
)

// newTransport checks the address of every connection after name resolution, so redirects and DNS rebinding are
// covered. No proxy: the guard would judge the proxy's address instead of the feed's. Without keepAlive every fetch
// has its own connection: the next one is usually of another host. With it, an idle connection lasts just long enough
// for a caller that pauses between two feeds of a host.
func newTransport(keepAlive bool) *http.Transport {
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: connectLimit, Control: netguard.Control}).DialContext,
		TLSHandshakeTimeout: connectLimit,
		ForceAttemptHTTP2:   !keepAlive,
		DisableKeepAlives:   !keepAlive,
	}
	if keepAlive {
		// No HTTP/2: net/http does not retry its request on a reused connection the server just dropped, as it does for
		// HTTP/1.1, and one fetch per host at a time gains nothing from multiplexing.
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP1(true)
		tr.MaxIdleConns = 256 // well above the fetches a caller runs at once: other hosts must not evict a paused one
		tr.MaxIdleConnsPerHost = 1
		tr.IdleConnTimeout = 5 * time.Second
	}
	return tr
}

func (c *Client) roundTripper() http.RoundTripper {
	switch {
	case c.transport != nil:
		return c.transport
	case c.KeepAlive:
		return keepAliveTransport
	default:
		return guardedTransport
	}
}

// drain reads what is left of a body, as HTTP/1.1 reuses a connection only after EOF. net/http does so on Close, but
// gives up after 50 ms, less than a round trip to a distant host. A body too long or too slow costs its connection.
func drain(body io.Reader, cancel context.CancelFunc) {
	defer time.AfterFunc(drainLimit, cancel).Stop()
	_, _ = io.CopyN(io.Discard, body, drainBytes)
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
		return nil, fmt.Errorf("larger than %d bytes", maxBytes)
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
