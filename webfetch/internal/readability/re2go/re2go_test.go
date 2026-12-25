package re2go

import (
	"strings"
	"testing"
)

func Test_IsNegativeClass(t *testing.T) {
	tests := map[string]bool{
		"-ad-":           true,
		"ad-banner":      true,
		"banner":         true,
		"class hid good": true,
		"class hid":      true,
		"com-":           true,
		"combx":          true,
		"comment":        true,
		"contact":        true,
		"d-none":         true,
		"footer":         true,
		"gdpr":           true,
		"hid class":      true,
		"hid":            true,
		"hidden":         true,
		"masthead":       true,
		"meta":           true,
		"outbrain":       true,
		"promo":          true,
		"related":        true,
		"share":          true,
		"shopping":       true,
		"shoutbox":       true,
		"sidebar":        true,
		"skyscraper":     true,
		"sponsor":        true,
		"tags":           true,
		"widget":         true,

		"catalog":         false,
		"details":         false,
		"foot":            false,
		"footnote":        false,
		"gallery":         false,
		"media":           false,
		"navbar":          false,
		"news-feed":       false,
		"overview":        false,
		"profile":         false,
		"scroll":          false,
		"sad-nonet":       false,
		"support":         false,
		"tool":            false,
		"toolbar":         false,
		"user-menu":       false,
		"visually-hidden": false,
	}
	for matchString, expected := range tests {
		if got := IsNegativeClass(matchString); got != expected {
			t.Errorf("IsNegativeClass(%q): expected %v, got %v", matchString, expected, got)
		}
		upper := strings.ToUpper(matchString)
		if got := IsNegativeClass(upper); got != expected {
			t.Errorf("IsNegativeClass(%q): expected %v, got %v", upper, expected, got)
		}
	}
}

func Test_CSSUtilityClasses(t *testing.T) {
	// Utility classnames, like for example those found in Tailwind projects, that should generally
	// never trigger any content scoring heuristics. Known exceptions: text-* and content-* do.
	tests := []string{
		"overflow-hidden",
		"sm:hidden",
		"stacked-navigation--hidden",
		"py-3 details-overlay-dark",
		"overflow-x-scroll",
	}
	for _, matchString := range tests {
		if IsPositiveClass(matchString) {
			t.Errorf("IsPositiveClass() triggered by CSS utility class %q", matchString)
		}
		if IsNegativeClass(matchString) {
			t.Errorf("IsNegativeClass() triggered by CSS utility class %q", matchString)
		}
		if MaybeItsACandidate(matchString) {
			t.Errorf("MaybeItsACandidate() triggered by CSS utility class %q", matchString)
		}
		if IsUnlikelyCandidates(matchString) {
			t.Errorf("IsUnlikelyCandidates() triggered by CSS utility class %q", matchString)
		}
	}
}
