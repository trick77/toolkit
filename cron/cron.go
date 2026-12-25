// Package cron is a five-field cron on a wall clock, and templates of one: a
// field may hold "~" or "a~b", a slot drawn at random once and then kept, so
// schedules described alike ("once a day") do not all run at the same minute.
package cron

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the container image has no zoneinfo; a schedule's timezone must load anyway
)

// gapHorizon is how far ahead MinGap looks. Eight days covers every weekly
// pattern once plus the wrap into the next week.
const gapHorizon = 8 * 24 * time.Hour

// longGapHorizon covers every month once plus the wrap into the next year.
const longGapHorizon = 400 * 24 * time.Hour

// leapGapHorizon reaches a leap year from anywhere, across a century year without one (2100).
const leapGapHorizon = 9 * 366 * 24 * time.Hour

// weekdayGapHorizon reaches a year in which any date falls on any weekday: 29 February meets a given one every 28
// years, 40 across a century year without one.
const weekdayGapHorizon = 41 * 366 * 24 * time.Hour

// resolveAttempts bounds the draws for a template whose free fields can land
// too close together ("twice a day" drawing 10:xx and 19:xx).
const resolveAttempts = 50

// ErrTooOften is a schedule whose runs come closer together than the caller's
// floor allows.
var ErrTooOften = errors.New("the schedule runs too often")

// ErrZone is a timezone name that names no zone, or the server's own.
var ErrZone = errors.New("unknown timezone")

// LoadLocation resolves a timezone name: "" and "UTC" are UTC, every other
// one is an IANA "Area/City". "Local" is refused, it is the server's zone,
// never a user's; so are the files a host's zoneinfo holds beside the zones
// ("localtime", "posixrules"), which load on the host and not in a container.
func LoadLocation(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "UTC" {
		return time.UTC, nil
	}
	if !strings.Contains(name, "/") {
		return nil, fmt.Errorf("%w %q", ErrZone, name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil || loc == time.Local {
		return nil, fmt.Errorf("%w %q", ErrZone, name)
	}
	return loc, nil
}

// ErrNeverRuns is a schedule with no run in the next five years (a 30th of
// February).
var ErrNeverRuns = errors.New("the schedule never runs")

// field is one cron field's range and its set of allowed values.
type field struct {
	name     string
	min, max int
	drawMax  int // the highest value a bare "~" draws
}

var fields = [5]field{
	{"minute", 0, 59, 59},
	{"hour", 0, 23, 23},
	{"day of month", 1, 31, 28}, // a drawn day is one every month has
	{"month", 1, 12, 12},
	{"day of week", 0, 7, 6}, // 7 is Sunday again, as in most crons
}

const sunday7 = 7

// bits is the set of values a field allows.
type bits uint64

func (b bits) has(v int) bool { return b&(1<<uint(v)) != 0 }

// Spec is a parsed five-field cron: minute, hour, day of month, month, day of
// week (0 or 7 = Sunday). Day of month and day of week combine as cron does:
// when neither starts with "*", either matching is enough; otherwise both
// must match.
type Spec struct {
	expr                     string
	minute, hour, dom        bits
	month, dow               bits
	domStar, dowStar         bool // the field starts with "*"
	domAll, dowAll, monthAll bool // the field allows every value
	minutes, hours           []int
	daysOfMonth, weekdays    []int
}

// String is the expression the spec was parsed from.
func (s Spec) String() string { return s.expr }

// ParseCron parses a concrete five-field cron expression: "*", numbers,
// ranges "a-b", steps "*/n", "a-b/n" and "a/n" (from a to the field's end),
// and comma lists of those.
func ParseCron(expr string) (Spec, error) {
	parts := strings.Fields(expr)
	if len(parts) != len(fields) {
		return Spec{}, fmt.Errorf("cron needs 5 fields, got %d", len(parts))
	}
	spec := Spec{expr: strings.Join(parts, " ")}
	sets := make([]bits, len(fields))
	for i, part := range parts {
		set, err := parseField(part, fields[i])
		if err != nil {
			return Spec{}, err
		}
		sets[i] = set
	}
	spec.minute, spec.hour, spec.dom, spec.month, spec.dow = sets[0], sets[1], sets[2], sets[3], sets[4]
	spec.domStar = strings.HasPrefix(parts[2], "*")
	spec.dowStar = strings.HasPrefix(parts[4], "*")
	spec.minutes = members(spec.minute, fields[0])
	spec.hours = members(spec.hour, fields[1])
	spec.daysOfMonth = members(spec.dom, fields[2])
	spec.weekdays = members(spec.dow, fields[4])
	spec.domAll = len(spec.daysOfMonth) == 31
	spec.dowAll = len(spec.weekdays) == 7
	spec.monthAll = len(members(spec.month, fields[3])) == 12
	return spec, nil
}

func parseField(part string, f field) (bits, error) {
	var set bits
	for _, item := range strings.Split(part, ",") {
		step, stepped := 1, false
		if base, s, ok := strings.Cut(item, "/"); ok {
			n, err := number(s)
			// A step past the field's range walks nowhere, and a huge one would wrap the walk below.
			if err != nil || n < 1 || n > f.max {
				return 0, fmt.Errorf("%s: bad step %q", f.name, item)
			}
			item, step, stepped = base, n, true
		}
		lo, hi := f.min, f.max
		switch {
		case item == "*":
		case strings.Contains(item, "-"):
			a, b, _ := strings.Cut(item, "-")
			var err error
			if lo, err = fieldValue(a, f); err != nil {
				return 0, err
			}
			if hi, err = fieldValue(b, f); err != nil {
				return 0, err
			}
			if lo > hi {
				return 0, fmt.Errorf("%s: empty range %q", f.name, item)
			}
		default:
			v, err := fieldValue(item, f)
			if err != nil {
				return 0, err
			}
			lo, hi = v, v
			if stepped { // "5/15": from 5 to the end, as other crons read it
				hi = f.max
			}
		}
		for v := lo; v <= hi; v += step {
			set |= 1 << uint(v)
		}
	}
	// Folded only now: a range ending in 7 ("5-7", "0-7") is walked first.
	if f.max == sunday7 && set.has(sunday7) {
		set = set&^(1<<sunday7) | 1
	}
	return set, nil
}

// number reads plain digits: Atoi alone takes a sign, which no cron does.
func number(s string) (int, error) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, strconv.ErrSyntax
	}
	return strconv.Atoi(s)
}

func fieldValue(s string, f field) (int, error) {
	v, err := number(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number", f.name, s)
	}
	if v < f.min || v > f.max {
		return 0, fmt.Errorf("%s: %d is outside %d-%d", f.name, v, f.min, f.max)
	}
	return v, nil
}

func members(b bits, f field) []int {
	var out []int
	for v := f.min; v <= f.max; v++ {
		if b.has(v) {
			out = append(out, v)
		}
	}
	return out
}

func (s Spec) dayMatches(wall time.Time) bool {
	dom := s.dom.has(wall.Day())
	dow := s.dow.has(int(wall.Weekday()))
	if s.domStar || s.dowStar {
		return dom && dow
	}
	return dom || dow
}

// shiftMargin is more than any daylight-saving switch moves the wall clock.
// Around one, the order of the wall-clock slots is not the order of their
// instants: Next looks this far to both sides of the wall time it is asked for.
const shiftMargin = 3 * time.Hour

// nextSlot is the first wall-clock minute after wall the spec matches, both
// read as if they were UTC; zero when none comes before limit.
func (s Spec) nextSlot(wall, limit time.Time) time.Time {
	wall = wall.Truncate(time.Minute).Add(time.Minute)
	for wall.Before(limit) {
		switch {
		case !s.month.has(int(wall.Month())):
			wall = time.Date(wall.Year(), wall.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !s.dayMatches(wall):
			wall = time.Date(wall.Year(), wall.Month(), wall.Day()+1, 0, 0, 0, 0, time.UTC)
		case !s.hour.has(wall.Hour()):
			wall = wall.Truncate(time.Hour).Add(time.Hour)
		case !s.minute.has(wall.Minute()):
			wall = wall.Add(time.Minute)
		default:
			return wall
		}
	}
	return time.Time{}
}

// Next returns the first run strictly after after, on the wall clock of loc;
// zero when none falls within five years (a 31st of February). It walks the
// wall clock in a zone without daylight saving, so a run at a time the switch
// skips lands at the instant time.Date gives it, and one at a time the switch
// repeats runs once.
func (s Spec) Next(after time.Time, loc *time.Location) time.Time {
	// shifts: the zone's offset changes within the margin around t. Only there does the wide look below matter.
	shifts := func(t time.Time) bool {
		_, before := t.Add(-shiftMargin).In(loc).Zone()
		_, behind := t.Add(shiftMargin).In(loc).Zone()
		return before != behind
	}
	wall := wallClock(after, loc)
	limit := wall.AddDate(5, 0, 0)
	if shifts(after) {
		// From before after's wall time: in the hour a switch repeats or skips, a slot whose wall time has passed
		// can still be an instant to come.
		wall = wall.Add(-shiftMargin)
	}
	var best, stop time.Time
	for {
		wall = s.nextSlot(wall, limit)
		if wall.IsZero() || (!best.IsZero() && wall.After(stop)) {
			return best
		}
		at := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, loc)
		switch {
		case !at.After(after):
		case best.IsZero():
			if !shifts(at) {
				return at
			}
			// Not yet the answer: a later slot can be the earlier instant (02:45 moved to 03:45, then 03:15).
			best, stop = at, wall.Add(shiftMargin)
		case at.Before(best):
			best = at
		}
	}
}

// NextRuns returns the next n runs after after; none for an n below one.
func (s Spec) NextRuns(after time.Time, loc *time.Location, n int) []time.Time {
	var runs []time.Time
	for len(runs) < n {
		next := s.Next(after, loc)
		if next.IsZero() {
			break
		}
		runs = append(runs, next)
		after = next
	}
	return runs
}

// MinGap is the shortest wall-clock time between two consecutive runs within
// the horizon after the first one after from, and the horizon itself when
// fewer than two fall in it. The horizon is eight days; 400 for a spec that
// names days of the month or months, whose close pairs come once a month or a
// year; nine years for one that names the 29th of February, next to the 1st
// of March only in a leap year; 41 for one that names days of the month and
// weekdays, which meet only in some years. It reads the wall clock's slots, not elapsed
// time: 20:00 to 08:00 is twelve hours even on the night a daylight-saving
// switch makes it eleven, and 02:30 to 14:30 on the day 02:30 does not exist.
func (s Spec) MinGap(from time.Time, loc *time.Location) time.Duration {
	return s.gap(from, loc, 0)
}

// gap is MinGap, done as soon as the gap is below floor: what it returns then is below floor, not the shortest.
func (s Spec) gap(from time.Time, loc *time.Location, floor time.Duration) time.Duration {
	gap := longGapHorizon
	switch {
	case !s.domAll && !s.dowAll:
		gap = weekdayGapHorizon
	case s.domStar && s.domAll && s.monthAll:
		gap = gapHorizon
	case !s.domAll && s.dom.has(29) && s.month.has(2):
		gap = leapGapHorizon
	}
	start := wallClock(from, loc)
	prev := s.nextSlot(start, start.AddDate(5, 0, 0))
	if prev.IsZero() {
		return gap
	}
	end := prev.Add(gap).Add(time.Minute)
	for gap > time.Minute && gap >= floor { // no two slots are closer than a minute
		next := s.nextSlot(prev, end)
		if next.IsZero() {
			break
		}
		gap = min(gap, next.Sub(prev))
		prev = next
	}
	return gap
}

// wallClock is t's local date and time in loc, read as if it were UTC.
func wallClock(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), 0, 0, time.UTC)
}

// ResolveTemplate draws a concrete cron from a template: "~" in a field is a
// random value in the field's whole range (a day of the month up to the 28th,
// which every month has), "a~b" one in that range; every other token is kept.
// It redraws while the result never runs (a drawn 30th of February) or runs
// closer together than minGap (see MinGap), and returns ErrNeverRuns or
// ErrTooOften when no draw works.
func ResolveTemplate(template string, loc *time.Location, from time.Time, rng *rand.Rand, minGap time.Duration) (Spec, error) {
	parts := strings.Fields(template)
	if len(parts) != len(fields) {
		return Spec{}, fmt.Errorf("cron template needs 5 fields, got %d", len(parts))
	}
	drawsLeft := resolveAttempts
	if !strings.Contains(template, "~") {
		// Nothing to draw: one look decides.
		drawsLeft = 1
	}
	failure := ErrNeverRuns
	for ; drawsLeft > 0; drawsLeft-- {
		drawn := make([]string, len(parts))
		for i, part := range parts {
			value, err := drawField(part, fields[i], rng)
			if err != nil {
				return Spec{}, err
			}
			drawn[i] = value
		}
		spec, err := ParseCron(strings.Join(drawn, " "))
		if err != nil {
			return Spec{}, err
		}
		if spec.Next(from, loc).IsZero() {
			continue
		}
		if spec.gap(from, loc, minGap) >= minGap {
			return spec, nil
		}
		failure = ErrTooOften
	}
	return Spec{}, failure
}

func drawField(part string, f field, rng *rand.Rand) (string, error) {
	items := strings.Split(part, ",")
	for i, item := range items {
		if !strings.Contains(item, "~") {
			continue
		}
		// A step on a drawn range ("1~5/2") has no single value to draw.
		if strings.Contains(item, "/") {
			return "", fmt.Errorf("%s: a drawn range takes no step: %q", f.name, item)
		}
		lo, hi := f.min, f.drawMax
		if item != "~" {
			a, b, _ := strings.Cut(item, "~")
			var err error
			if lo, err = fieldValue(a, f); err != nil {
				return "", err
			}
			if hi, err = fieldValue(b, f); err != nil {
				return "", err
			}
			if lo > hi {
				return "", fmt.Errorf("%s: empty range %q", f.name, item)
			}
		}
		items[i] = strconv.Itoa(lo + rng.IntN(hi-lo+1))
	}
	return strings.Join(items, ","), nil
}

// ValidTemplate reports whether template is five fields of known tokens, so a
// gate reply that is not a template fails before anything is drawn.
func ValidTemplate(template string) bool {
	parts := strings.Fields(template)
	if len(parts) != len(fields) {
		return false
	}
	for i, part := range parts {
		items := strings.Split(part, ",")
		for j, item := range items {
			if strings.Contains(item, "~") && strings.Contains(item, "/") {
				return false
			}
			if item == "~" {
				items[j] = "*"
			} else {
				items[j] = strings.Replace(item, "~", "-", 1)
			}
		}
		if _, err := parseField(strings.Join(items, ","), fields[i]); err != nil {
			return false
		}
	}
	return true
}

// maxDescribedDays is how many days of the month Describe spells out.
const maxDescribedDays = 4

var weekdayNames = [7]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// Describe renders the spec in plain English: "Weekly on Thursday at 14:37",
// "Daily at 07:52"; "On cron <expr>" for one it has no words for.
func (s Spec) Describe() string {
	times := s.describeTimes()
	if times == "" {
		return "On cron " + s.expr
	}
	// A field that is free: every value, and written with a star, so the other day field alone decides.
	domFree, dowFree := s.domStar && s.domAll, s.dowStar && s.dowAll
	var days string
	switch {
	case s.domAll && s.dowAll:
		days = "Daily"
	case domFree && isWeekdays(s.weekdays):
		days = "Monday to Friday"
	case domFree && len(s.weekdays) == 1:
		days = "Weekly on " + weekdayNames[s.weekdays[0]]
	case domFree:
		names := make([]string, len(s.weekdays))
		for i, d := range s.weekdays {
			names[i] = weekdayNames[d]
		}
		days = "On " + strings.Join(names, ", ")
	case dowFree && len(s.daysOfMonth) <= maxDescribedDays:
		ords := make([]string, len(s.daysOfMonth))
		for i, d := range s.daysOfMonth {
			ords[i] = ordinal(d)
		}
		days = "Monthly on the " + strings.Join(ords, " and ")
	default:
		return "On cron " + s.expr
	}
	if !s.monthAll {
		var months []string
		for _, m := range members(s.month, fields[3]) {
			months = append(months, time.Month(m).String()[:3])
		}
		days += " in " + strings.Join(months, ", ")
	}
	return days + " at " + times
}

func (s Spec) describeTimes() string {
	if len(s.minutes) != 1 || len(s.hours) == 0 || len(s.hours) > 3 {
		return ""
	}
	out := make([]string, len(s.hours))
	for i, h := range s.hours {
		out[i] = fmt.Sprintf("%02d:%02d", h, s.minutes[0])
	}
	return strings.Join(out, " and ")
}

func isWeekdays(days []int) bool {
	return len(days) == 5 && days[0] == 1 && days[4] == 5
}

func ordinal(n int) string {
	suffix := "th"
	switch {
	case n%100 >= 11 && n%100 <= 13:
	case n%10 == 1:
		suffix = "st"
	case n%10 == 2:
		suffix = "nd"
	case n%10 == 3:
		suffix = "rd"
	}
	return strconv.Itoa(n) + suffix
}
