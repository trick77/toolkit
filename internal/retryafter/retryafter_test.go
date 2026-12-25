package retryafter

import (
	"math"
	"net/http"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":     0,
		"30":   30 * time.Second,
		" 5 ":  5 * time.Second,
		"0":    0,
		"-5":   0,
		"soon": 0,
		now.Add(45 * time.Second).Format(http.TimeFormat): 45 * time.Second,
		now.Add(-time.Hour).Format(http.TimeFormat):       0,
		"99999999999999":       math.MaxInt64, // past what a Duration holds
		"99999999999999999999": 0,             // past an int64
	} {
		if got := Parse(v, now); got != want {
			t.Errorf("Parse(%q) = %v, want %v", v, got, want)
		}
	}
}
