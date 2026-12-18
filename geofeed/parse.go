package geofeed

import (
	"bufio"
	"encoding/csv"
	"io"
	"iter"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Line and field caps in bytes: a geofeed line is a prefix and four short location fields.
const (
	maxLine  = 1024
	maxField = 256
)

// Parse yields the usable entries of a feed in file order and skips every other line. Of lines with the same prefix
// the first counts. A read error ends the sequence.
func Parse(r io.Reader) iter.Seq[Entry] {
	return func(yield func(Entry) bool) {
		seen := map[netip.Prefix]struct{}{}
		for e, ok := range Lines(r) {
			if !ok {
				continue
			}
			if _, dup := seen[e.Prefix]; dup {
				continue
			}
			seen[e.Prefix] = struct{}{}
			if !yield(e) {
				return
			}
		}
	}
}

// Lines is Parse for a caller that counts what Parse skips: it yields every line but blank ones and comments, with
// its entry or false for an unusable line, and repeated prefixes too.
func Lines(r io.Reader) iter.Seq2[Entry, bool] {
	return func(yield func(Entry, bool) bool) {
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			line, ok, err := readLine(br)
			if err != nil {
				return
			}
			line = strings.TrimSpace(strings.TrimPrefix(cutComment(line), "\ufeff"))
			if line == "" {
				continue
			}
			var e Entry
			if ok {
				e, ok = parseEntry(line)
			}
			if !yield(e, ok) {
				return
			}
		}
	}
}

// cutComment drops a comment: from a '#' to the end of the line, also after an entry (RFC 8805 §2.1). A '#' inside
// quotes is data ("Hawke&#039;s Bay, HB"), unless the quotes never close.
func cutComment(line string) string {
	first, quoted := -1, false
	for i := range len(line) {
		switch line[i] {
		case '"':
			quoted = !quoted
		case '#':
			if !quoted {
				return line[:i]
			}
			if first < 0 {
				first = i
			}
		}
	}
	if quoted && first >= 0 {
		return line[:first]
	}
	return line
}

// readLine returns the next line without its terminator: LF, CRLF or, from old spreadsheet exports, CR alone (CRLF
// yields an empty line more; a CR before a closing quote and a comma is data). ok is false for a line over maxLine, which is consumed.
func readLine(r *bufio.Reader) (line string, ok bool, err error) {
	var b []byte
	tooLong := false
	for {
		c, err := r.ReadByte()
		if err == io.EOF && len(b) > 0 { // the last line has no terminator
			c, err = '\n', nil
		}
		switch {
		case err != nil:
			return "", false, err
		case c == '\n' || c == '\r' && !closesQuote(r):
			return string(b), !tooLong, nil
		case len(b) == maxLine:
			tooLong = true
		default:
			b = append(b, c)
		}
	}
}

// closesQuote reports whether a closing quote and a comma come next. Not by counting quotes: one stray quote would join
// all lines after it.
func closesQuote(r *bufio.Reader) bool {
	next, _ := r.Peek(2)
	return string(next) == `",`
}

// parseEntry reads "prefix,country,region,city,postal" (RFC 8805 §2.1.1). The prefix may be a bare address (a host
// route) and has its host bits cleared; country is two letters or empty; extra fields are ignored. The line is CSV
// (RFC 4180, as §2.1.1 says): a quoted field may hold a comma ("Washington, D.C.").
func parseEntry(line string) (Entry, bool) {
	var fields []string
	if strings.Contains(line, `"`) {
		r := csv.NewReader(strings.NewReader(line))
		r.FieldsPerRecord, r.LazyQuotes, r.TrimLeadingSpace = -1, true, true
		var err error
		if fields, err = r.Read(); err != nil {
			return Entry{}, false
		}
	} else { // nearly every line: a csv.Reader allocates 4 KB, and a large feed has 300,000 lines
		fields = strings.Split(line, ",")
	}
	for i := range fields {
		fields[i] = strings.TrimSpace(clean(fields[i]))
		if len(fields[i]) > maxField {
			return Entry{}, false
		}
	}
	p, ok := parsePrefix(fields[0])
	if !ok {
		return Entry{}, false
	}
	field := func(i int) string {
		if i < len(fields) {
			return fields[i]
		}
		return ""
	}
	cc := strings.ToUpper(field(1))
	if cc != "" && (len(cc) != 2 || !isLetter(cc[0]) || !isLetter(cc[1])) {
		return Entry{}, false
	}
	return Entry{Prefix: p, Country: cc, Region: field(2), City: field(3), Postal: field(4)}, true
}

func isLetter(c byte) bool { return c >= 'A' && c <= 'Z' }

// parsePrefix refuses zones and IPv4-mapped IPv6: neither is a block anyone routes.
func parsePrefix(s string) (netip.Prefix, bool) {
	var p netip.Prefix
	if strings.Contains(s, "/") {
		var err error
		if p, err = netip.ParsePrefix(s); err != nil {
			return netip.Prefix{}, false
		}
	} else {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return netip.Prefix{}, false
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	return p.Masked(), !p.Addr().Is4In6()
}

// clean drops invalid UTF-8 and the characters that show nothing or, the bidi controls, reorder the text of the page
// around them. Whitespace controls become a space, so words stay apart.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f':
			return ' '
		case unicode.IsControl(r), r == utf8.RuneError, unicode.Is(unicode.Co, r), unicode.Is(unicode.Bidi_Control, r):
			return -1
		case r == '\u200b', r == '\ufeff', r == '\u00ad', r == '\u2060': // zero-width space, BOM, soft hyphen, word joiner
			return -1
		}
		return r
	}, s)
}
