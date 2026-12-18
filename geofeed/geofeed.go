// Package geofeed fetches and parses geofeeds (RFC 8805): CSV files in which a network operator declares where its
// prefixes are. Everything in a feed is self-declared and untrusted, the URL included: anyone can name one in WHOIS.
package geofeed

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"
)

// Entry is one usable geofeed line (RFC 8805 §2.1.1); empty fields are "".
type Entry struct {
	Prefix  netip.Prefix // masked; a bare address is a host route
	Country string       // two upper-case letters or ""
	Region  string
	City    string
	Postal  string
}

var (
	// ErrGone is a feed its server says does not exist (404, 410).
	ErrGone = errors.New("geofeed gone")
	// ErrEmpty is a geofeed file without a usable entry.
	ErrEmpty = errors.New("geofeed without an entry")
	// ErrNoFeed is a 200 response Parse reads no entry from and that is not plainly empty: a block page, an error
	// text, a feed in another format.
	ErrNoFeed = errors.New("no geofeed file in the response")
)

// StatusError is a response other than 200. It matches ErrGone for 404 and 410.
type StatusError struct {
	Code       int
	RetryAfter time.Duration // what the server asks for, 0 if nothing; not capped
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// Is makes errors.Is(err, ErrGone) hold for a 404 or 410.
func (e *StatusError) Is(target error) bool {
	return target == ErrGone && (e.Code == http.StatusNotFound || e.Code == http.StatusGone) //nolint:errorlint // an Is method compares
}
