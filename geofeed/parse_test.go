package geofeed

import (
	"slices"
	"strings"
	"testing"
)

func entryString(e Entry) string {
	return e.Prefix.String() + " " + e.Country + "|" + e.Region + "|" + e.City + "|" + e.Postal
}

func parseStrings(body string) []string {
	var out []string
	for e := range Parse(strings.NewReader(body)) {
		out = append(out, entryString(e))
	}
	return out
}

func TestParse(t *testing.T) {
	body := "# comment\n\ufeff10.2.0.0/24,de,DE-BE,Berlin,10115\n\n10.1.5.0/24,DE,,,\r\n" +
		"2001:db8:1::/48,CH,CH-ZH,Z\u00fcrich,\n10.2.0.0/24,AT\n10.2.0.9/24,FR\n10.3.0.1\nnot-a-prefix,DE\n10.4.0.0/24,DEU\n" +
		"10.5.0.0/24,DE"
	want := []string{
		"10.2.0.0/24 DE|DE-BE|Berlin|10115", // the first of three lines for this prefix
		"10.1.5.0/24 DE|||",
		"2001:db8:1::/48 CH|CH-ZH|Z\u00fcrich|",
		"10.3.0.1/32 |||",
		"10.5.0.0/24 DE|||",
	}
	if got := parseStrings(body); !slices.Equal(got, want) {
		t.Errorf("entries\n got %q\nwant %q", got, want)
	}
}

func TestParse_comments(t *testing.T) {
	got := parseStrings("10.0.0.0/24,DE # office\n10.0.1.0/24 # x\n10.0.2.0/24,DE,DE-BE,Berlin,10115 # x, y\n #10.0.3.0/24\n")
	want := []string{"10.0.0.0/24 DE|||", "10.0.1.0/24 |||", "10.0.2.0/24 DE|DE-BE|Berlin|10115"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestParse_lineEndings(t *testing.T) {
	want := []string{"10.0.0.0/24 DE|||", "10.0.1.0/24 AT|||"}
	for _, end := range []string{"\n", "\r\n", "\r"} {
		if got := parseStrings("# x" + end + "10.0.0.0/24,DE" + end + "10.0.1.0/24,AT" + end); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", end, got, want)
		}
	}
}

// Inside quotes neither '#' nor CR ends anything (the first two are from real feeds), and a stray quote joins no lines.
func TestParse_quoted(t *testing.T) {
	for body, want := range map[string][]string{
		"10.0.0.0/24,NZ,,\"Hawke&#039;s Bay, HB\",4294 # x\n":                         {"10.0.0.0/24 NZ||Hawke&#039;s Bay, HB|4294"},
		"\"10.0.0.0/21\r\",US,US-VA,Culpeper,\r\n10.1.0.0/24,DE\r\n":                  {"10.0.0.0/21 US|US-VA|Culpeper|", "10.1.0.0/24 DE|||"},
		"10.0.0.0/24,DE,,\"Bonn # x\n10.1.0.0/24,DE\n":                                {"10.0.0.0/24 DE||Bonn|", "10.1.0.0/24 DE|||"},
		"\"10.0.0.0/24\",DE\r\"10.1.0.0/24\",AT\r":                                    {"10.0.0.0/24 DE|||", "10.1.0.0/24 AT|||"},
		"# 19\" racks\r10.0.0.0/24,DE\r10.1.0.0/24,AT\r":                              {"10.0.0.0/24 DE|||", "10.1.0.0/24 AT|||"},
		"10.0.0.0/24,DE,,Bonn\"\r\"10.1.0.0/24\",AT\r":                                {"10.0.0.0/24 DE||Bonn\"|", "10.1.0.0/24 AT|||"},
		"10.0.0.0/24,DE,,\"" + strings.Repeat("x", maxLine) + "\",\r10.1.0.0/24,AT\r": {"10.1.0.0/24 AT|||"},
	} {
		if got := parseStrings(body); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
}

func TestLines(t *testing.T) {
	body := "# x\n\n10.0.0.0/24,DE\n10.0.0.0/24,AT\njunk # x\n" + strings.Repeat("x", maxLine+1) + "\n#" + strings.Repeat("x", maxLine) + "\n10.0.1.0/24"
	var got []string
	for e, ok := range Lines(strings.NewReader(body)) {
		if !ok {
			got = append(got, "unusable")
			continue
		}
		got = append(got, entryString(e))
	}
	if want := []string{"10.0.0.0/24 DE|||", "10.0.0.0/24 AT|||", "unusable", "unusable", "10.0.1.0/24 |||"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestParse_stopsWhenTheCallerDoes(t *testing.T) {
	n := 0
	for range Parse(strings.NewReader("10.0.0.0/24\n10.0.1.0/24\n")) {
		n++
		break
	}
	if n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
}

func TestParse_skipsLongLines(t *testing.T) {
	pad := func(n int) string { // a line of n bytes that is an entry but for its length
		const head = "10.0.1.0/24,DE,,,,"
		return head + strings.Repeat("x,", (n-len(head))/2)
	}
	for _, tc := range []struct {
		name, line string
		kept       bool
	}{{"at the cap", pad(maxLine), true}, {"over the cap", pad(maxLine + 2), false}, {"over the read buffer", pad(70 << 10), false}} {
		got := parseStrings("10.0.0.0/24,DE\n" + tc.line + "\n10.0.2.0/24,DE")
		want := []string{"10.0.0.0/24 DE|||", "10.0.1.0/24 DE|||", "10.0.2.0/24 DE|||"}
		if !tc.kept {
			want = slices.Delete(want, 1, 2)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, want)
		}
	}
	if got := parseStrings(pad(70 << 10)); got != nil {
		t.Errorf("a long last line: %q", got)
	}
}

func TestParseEntry(t *testing.T) {
	for line, want := range map[string]string{
		"1.2.3.0/24,us,US-CA,San Jose,95141":                "1.2.3.0/24 US|US-CA|San Jose|95141",
		"1.2.3.4/24,US":                                     "1.2.3.0/24 US|||",
		" 1.2.3.0/24 , US , , x ":                           "1.2.3.0/24 US||x|",
		"2001:db8::1":                                       "2001:db8::1/128 |||",
		"1.2.3.0/24,,,,,extra":                              "1.2.3.0/24 |||",
		"1.2.3.0/24,US,,Caf\u00e9\u200b,":                   "1.2.3.0/24 US||Caf\u00e9|",
		`1.2.3.0/24,US,US-DC,"Washington, D.C.",20001`:      "1.2.3.0/24 US|US-DC|Washington, D.C.|20001",
		`1.2.3.0/24, US, US-DC, "Washington, D.C.", 20001`:  "1.2.3.0/24 US|US-DC|Washington, D.C.|20001",
		`1.2.3.0/24,US,,"Say ""hi""",`:                      `1.2.3.0/24 US||Say "hi"|`,
		`1.2.3.0/24,US,,a"b,`:                               `1.2.3.0/24 US||a"b|`,
		"1.2.3.0/24,US,,Bern\u202e\u2066\u200f\u061c,":      "1.2.3.0/24 US||Bern|",
		"1.2.3.0/24,US,,New\tYork\x00\x1b\xff,":             "1.2.3.0/24 US||New York|",
		"1.2.3.0/24,US,," + strings.Repeat("x", maxField):   "1.2.3.0/24 US||" + strings.Repeat("x", maxField) + "|",
		"1.2.3.0/33":                                        "",
		"1.2.3.0/24,USA":                                    "",
		"1.2.3.0/24,1A":                                     "",
		"fe80::1%eth0":                                      "",
		"::ffff:1.2.3.4":                                    "",
		"1.2.3.0/24,US,," + strings.Repeat("x", maxField+1): "",
	} {
		e, ok := parseEntry(line)
		got := ""
		if ok {
			got = entryString(e)
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}
