package webfetch

import (
	"net/url"
	"strings"
	"testing"
)

// A Selector sees the page's own href and src, as ExcludeSelectors does; the
// link still comes out absolute.
func TestExtract_SelectorMatchesRelativeLinksAsWritten(t *testing.T) {
	base, err := url.Parse("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	page := `<html><body><a href="/docs/x">X</a> <a href="/blog/y">Y</a></body></html>`
	got := extractContentFromHTML(page, base, Options{Selector: `a[href^="/docs"]`})
	if got != "[X](https://example.com/docs/x)" {
		t.Errorf("got %q", got)
	}
}

// x/net/html cannot render an <input> with children, which an unclosed <svg>
// makes: named as a failure, not dropped from the matches.
func TestExtract_UnrenderableMatchIsNotDropped(t *testing.T) {
	page := `<html><body><div class="card"><svg><path d="M0 0"/><input type="search"><label>Find</label> text</div>` +
		`<div class="card">second</div></body></html>`
	if got := extractContentFromHTML(page, nil, Options{Selector: ".card"}); got != errSimplify {
		t.Errorf("got %q, want %q", got, errSimplify)
	}
}

// ISO-2022-JP is all 7-bit, so its bytes are valid UTF-8 too.
func TestDecodeBody_MetaISO2022JP(t *testing.T) {
	got, err := decodeBody([]byte("<html><head><meta charset=\"iso-2022-jp\"></head><body>\x1b$BF|K\\\x1b(B</body></html>"), "text/html")
	if err != nil || !strings.Contains(got, "<body>日本</body>") {
		t.Errorf("got %q, %v", got, err)
	}
}

// A byte above 0x7F proves the meta charset wrong: the body is the UTF-8 it reads as.
func TestDecodeBody_MetaISO2022JPOnUTF8(t *testing.T) {
	const page = `<html><head><meta charset="iso-2022-jp"></head><body>Zürich 東京</body></html>`
	if got, err := decodeBody([]byte(page), "text/html"); err != nil || got != page {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestYAMLQuote_ControlCharacters(t *testing.T) {
	if got, want := yamlQuote("Jane\x01Doe \"J\"\n\\x"), `"Jane Doe \"J\" \\x"`; got != want {
		t.Errorf("yamlQuote = %s, want %s", got, want)
	}
}

// http.Transport dials without the request's deadline: only the dialer's own
// timeout moves a dial on from a dead address to the host's next one.
func TestDialer_TimesOutWithinTheFetch(t *testing.T) {
	if d := newDialer(); d.Timeout <= 0 || d.Timeout > fetchTimeout/2 {
		t.Errorf("dial timeout = %v, want it within half the fetch's %v", d.Timeout, fetchTimeout)
	}
}
