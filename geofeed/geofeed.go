// Package geofeed fetches and parses geofeeds (RFC 8805): CSV files in which a network operator declares where its
// prefixes are. Everything in a feed is self-declared and untrusted, the URL included: anyone can name one in WHOIS.
package geofeed

import (
	"errors"
	"net/netip"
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
)
