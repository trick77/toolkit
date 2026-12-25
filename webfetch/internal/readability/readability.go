// Package readability is a Go package that find the main readable
// content from a HTML page. It works by removing clutter like buttons,
// ads, background images, script, etc.
//
// This package is based from Readability.js by Mozilla, and written line
// by line to make sure it looks and works as similar as possible. This
// way, hopefully all web page that can be parsed by Readability.js
// are parse-able by go-readability as well.
//
// It is a copy of codeberg.org/readeck/go-readability/v2 v2.1.3 (MIT, see
// LICENSE), trimmed to what webfetch uses. The extraction algorithm
// (parser.go, re2go/) is unchanged. Differences from upstream:
//   - ParseAndMutate is the only entry point (no Parse, FromReader): the
//     caller builds the tree. No charset guess (gogs/chardet): the text must
//     be UTF-8, which webfetch's decodeBody guarantees. The NFC normalization
//     and soft-hyphen removal upstream applied while parsing are exported as
//     NormalizeText.
//   - PublishedTime parses with a fixed set of time layouts instead of
//     itlightning/dateparse; see parseTime.
//   - The go-shiori/dom helpers live in ./dom.
//   - Dropped: FromURL, FromDocument, ParseDocument, CheckDocument, the
//     render package (RenderText, Excerpt), ImageURL, Favicon, ModifiedTime,
//     all logging (Parser.Logger, inspect_node.go), the Parser options
//     MaxElemsToParse, KeepClasses, DisableJSONLD and AllowedVideoRegex (their
//     defaults are fixed), commented-out code.
//   - metadata: excerpt, image, favicon, modified time not computed. The
//     publishedTime lookups of dcterms.* and weibo:article:create_at are gone:
//     no key the meta patterns collect could match them.
//
// re2go/*.go are generated from re2go/*.re with
// `re2go -W -F --input-encoding utf8 --utf8 --no-generation-date -i X.re -o X.go`
// followed by gofmt.
package readability
