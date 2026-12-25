// Package retryafter reads the Retry-After header for the clients here.
package retryafter

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Parse reads a Retry-After value in either form RFC 9110 allows, seconds or
// an HTTP date (the time left until it, from now). Never negative; 0 when it
// is absent, unreadable or past.
func Parse(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		// Clamped: past what a Duration holds the multiply wraps, and a
		// negative wait sends the retry at once.
		if secs > math.MaxInt64/int64(time.Second) {
			return math.MaxInt64
		}
		return time.Duration(max(secs, 0)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}
