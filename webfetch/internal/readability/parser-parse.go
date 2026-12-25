package readability

import (
	"io"
	nurl "net/url"

	"github.com/trick77/toolkit/webfetch/internal/readability/dom"
	"golang.org/x/net/html"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// NormalizeText converts UTF-8 text from NFD to NFC and removes soft hyphens,
// useless in web pages; run it before html.Parse and ParseAndMutate.
// See: https://web.archive.org/web/19990117011731/http://www.hut.fi/~jkorpela/shy.html
// (From go-shiori/dom's Parse, which ran it after its charset guess.)
func NormalizeText(r io.Reader) io.Reader {
	fnSoftHyphen := func(r rune) bool { return r == 0xAD } // U+00AD SOFT HYPHEN
	softHyphenSet := runes.Predicate(fnSoftHyphen)
	transformer := transform.Chain(norm.NFD, runes.Remove(softHyphenSet), norm.NFC)
	return transform.NewReader(r, transformer)
}

// ParseAndMutate parses doc and finds the main readable content, mutating
// doc during parsing.
func (ps *Parser) ParseAndMutate(doc *html.Node, pageURL *nurl.URL) (Article, error) {
	ps.doc = doc

	// Reset parser data
	ps.articleTitle = ""
	ps.articleByline = ""
	ps.documentURI = pageURL
	ps.attempts = []parseAttempt{}
	// These flags could get modified during subsequent passes in grabArticle
	ps.flags = flags{
		stripUnlikelys:     true,
		useWeightClasses:   true,
		cleanConditionally: true,
	}

	// Unwrap image from noscript
	ps.unwrapNoscriptImages(ps.doc)

	// Extract JSON-LD metadata before removing scripts
	jsonLd := ps.getJSONLD()

	// Remove script tags from the document.
	ps.removeScripts(ps.doc)

	// Prepares the HTML document
	ps.prepDocument()

	// Fetch metadata
	metadata := ps.getArticleMetadata(jsonLd)
	ps.articleTitle = metadata["title"]
	ps.articleByline = metadata["byline"]

	// Try to grab article content
	articleContent := ps.grabArticle()
	var readableNode *html.Node

	if articleContent != nil {
		ps.postProcessContent(articleContent)
		readableNode = dom.FirstElementChild(articleContent)
	}

	return Article{
		title:         ps.articleTitle,
		byline:        ps.articleByline,
		Node:          readableNode,
		siteName:      metadata["siteName"],
		language:      ps.articleLang,
		publishedTime: metadata["publishedTime"],
	}, nil
}
