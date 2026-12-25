package cron

import (
	"errors"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// resolve12 is ResolveTemplate with a floor of twice a day.
func resolve12(template string, loc *time.Location, from time.Time, rng *rand.Rand) (Spec, error) {
	return ResolveTemplate(template, loc, from, rng, 12*time.Hour)
}

func TestResolveTemplateHoldsTheCallersFloor(t *testing.T) {
	from := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	rng := func() *rand.Rand { return rand.New(rand.NewPCG(1, 1)) }
	if _, err := ResolveTemplate("0 * * * *", time.UTC, from, rng(), time.Hour); err != nil {
		t.Fatalf("hourly with an hour's floor: %v", err)
	}
	if _, err := ResolveTemplate("0,30 * * * *", time.UTC, from, rng(), time.Hour); !errors.Is(err, ErrTooOften) {
		t.Fatalf("half-hourly with an hour's floor: err = %v, want ErrTooOften", err)
	}
	if _, err := ResolveTemplate("*/5 * * * *", time.UTC, from, rng(), 0); err != nil {
		t.Fatalf("no floor: %v", err)
	}
}

func TestMinGap(t *testing.T) {
	from := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"0 8,14 * * *": 6 * time.Hour,
		"0 9 * * *":    24 * time.Hour,
		"0 9 * * 1":    7 * 24 * time.Hour,
		"0 9 1 * *":    28 * 24 * time.Hour,  // 1 February to 1 March
		"0 9 1 6 *":    366 * 24 * time.Hour, // one run a year, June 2027 to June 2028
		"0 0 31 2 *":   400 * 24 * time.Hour, // none at all
		"* * * * *":    time.Minute,
		"0 9 * 2 *":    24 * time.Hour, // daily in February, seen from October
	}
	for expr, want := range cases {
		if got := mustCron(t, expr).MinGap(from, time.UTC); got != want {
			t.Errorf("MinGap(%q) = %v, want %v", expr, got, want)
		}
	}
}

// A close pair of days later in the month counts whatever day the schedule is looked at from.
func TestMinGapSeesEveryDayOfTheMonth(t *testing.T) {
	for _, expr := range []string{"0 6,20 1,15,16 * *", "0 6,20 1,31 * *"} {
		for _, day := range []int{10, 20} {
			from := time.Date(2026, 10, day, 0, 0, 0, 0, time.UTC)
			if got := mustCron(t, expr).MinGap(from, time.UTC); got != 10*time.Hour {
				t.Errorf("MinGap(%q) from the %dth = %v, want 10h", expr, day, got)
			}
			if _, err := resolve12(expr, time.UTC, from, rand.New(rand.NewPCG(1, 1))); !errors.Is(err, ErrTooOften) {
				t.Errorf("ResolveTemplate(%q) from the %dth: err = %v, want ErrTooOften", expr, day, err)
			}
		}
	}
}

// A run in the hour the switch skips is moved by it; the gap is the schedule's, not the moved instant's.
func TestMinGapIgnoresTheSkippedHour(t *testing.T) {
	loc := zurich(t)
	from := time.Date(2026, 3, 25, 12, 0, 0, 0, loc) // the switch is on the 29th
	if got := mustCron(t, "30 2,14 * * *").MinGap(from, loc); got != 12*time.Hour {
		t.Fatalf("MinGap = %v, want 12h", got)
	}
	if _, err := resolve12("30 2,14 * * *", loc, from, rand.New(rand.NewPCG(1, 1))); err != nil {
		t.Fatalf("02:30 and 14:30 rejected before spring forward: %v", err)
	}
	if _, err := ResolveTemplate("30 2 * * *", loc, from, rand.New(rand.NewPCG(1, 1)), 24*time.Hour); err != nil {
		t.Fatalf("daily at 02:30 rejected with a day's floor: %v", err)
	}
}

func TestDayOfWeekSevenInRanges(t *testing.T) {
	cases := map[string][]int{
		"0 9 * * 0-7": {0, 1, 2, 3, 4, 5, 6},
		"0 9 * * 5-7": {0, 5, 6},
		"0 9 * * 6-7": {0, 6},
		"0 9 * * 1-7": {0, 1, 2, 3, 4, 5, 6},
		"0 9 * * 7":   {0},
		"0 9 * * 5/2": {0, 5},
	}
	for expr, want := range cases {
		if got := mustCron(t, expr).weekdays; !slices.Equal(got, want) {
			t.Errorf("%q weekdays = %v, want %v", expr, got, want)
		}
	}
	if !ValidTemplate("0 9 * * 1~7") {
		t.Error("ValidTemplate refused 1~7")
	}
	// A bare "~" draws each weekday once: Sunday is not both 0 and 7.
	seen := map[int]int{}
	for seed := uint64(0); seed < 700; seed++ {
		spec, err := resolve12("0 9 * * ~", time.UTC, time.Now(), rand.New(rand.NewPCG(seed, 9)))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		seen[spec.weekdays[0]]++
	}
	if len(seen) != 7 || seen[0] > 200 {
		t.Errorf("weekdays drawn = %v, want seven about equally often", seen)
	}
	// A drawn range keeps its ends: 6~7 is Saturday or Sunday.
	drawn := map[int]bool{}
	for seed := uint64(0); seed < 40; seed++ {
		spec, err := resolve12("0 9 * * 6~7", time.UTC, time.Now(), rand.New(rand.NewPCG(seed, 9)))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		drawn[spec.weekdays[0]] = true
	}
	if !drawn[0] || !drawn[6] || len(drawn) != 2 {
		t.Errorf("6~7 drew %v, want Saturday and Sunday", drawn)
	}
}

func TestSteps(t *testing.T) {
	if got := mustCron(t, "0/15 * * * *").minutes; !slices.Equal(got, []int{0, 15, 30, 45}) {
		t.Errorf("0/15 minutes = %v", got)
	}
	if got := mustCron(t, "5/20 * * * *").minutes; !slices.Equal(got, []int{5, 25, 45}) {
		t.Errorf("5/20 minutes = %v", got)
	}
	if got := mustCron(t, "10-20/40 * * * *").minutes; !slices.Equal(got, []int{10}) {
		t.Errorf("10-20/40 minutes = %v", got)
	}
	for _, expr := range []string{"*/90 * * * *", "59/9223372036854775807 * * * *", "0 9 * * 6/9223372036854775807", "0 */24 * * *"} {
		if _, err := ParseCron(expr); err == nil {
			t.Errorf("ParseCron(%q) accepted a step past the field", expr)
		}
	}
	if _, err := ResolveTemplate("0/15 * * * *", time.UTC, time.Now(), rand.New(rand.NewPCG(1, 1)), time.Hour); !errors.Is(err, ErrTooOften) {
		t.Errorf("every 15 minutes with an hour's floor: err = %v, want ErrTooOften", err)
	}
}

// A day field that starts with a star narrows the other one, as in cron: every second day and a Monday.
func TestSteppedStarDayNarrows(t *testing.T) {
	spec := mustCron(t, "0 9 */2 * 1")
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) // a Sunday
	got := spec.NextRuns(from, time.UTC, 2)
	want := []time.Time{time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC), time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("NextRuns = %v, want Mondays with an odd date %v", got, want)
	}
}

// In the hour a switch repeats or skips, a slot whose wall time has passed can still be to come.
func TestNextInsideADaylightSavingWindow(t *testing.T) {
	loc := zurich(t)
	spec := mustCron(t, "30 2 * * *")
	// 25 October 2026: 02:00 to 03:00 happens twice, 00:00Z to 01:00Z as CEST and 01:00Z to 02:00Z as CET.
	run := spec.Next(time.Date(2026, 10, 25, 0, 20, 0, 0, time.UTC), loc)
	if run.Day() != 25 || run.In(loc).Hour() != 2 || run.In(loc).Minute() != 30 {
		t.Fatalf("run on the fall-back day = %v", run.In(loc))
	}
	for _, after := range []time.Time{run.Add(-50 * time.Minute), run.Add(-20 * time.Minute), run.Add(-time.Second)} {
		if got := spec.Next(after, loc); !got.Equal(run) {
			t.Errorf("Next(%v) = %v, want the day's run %v", after.UTC(), got.UTC(), run.UTC())
		}
	}
	if got := spec.Next(run, loc); got.In(loc).Day() != 26 {
		t.Errorf("Next(the run) = %v, want the 26th", got.In(loc))
	}
	// 29 March 2026: 02:30 does not exist and runs at 03:30 CEST, 01:30Z. At 03:10 CEST its wall time has passed.
	spring := time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)
	if got := spec.Next(time.Date(2026, 3, 29, 1, 10, 0, 0, time.UTC), loc); !got.Equal(spring) {
		t.Errorf("Next(03:10 CEST) = %v, want %v", got.UTC(), spring)
	}
}

// Slots the switch moves can swap places: 02:45 runs at 03:45, after 03:15.
func TestNextOrdersMovedSlotsByInstant(t *testing.T) {
	loc := zurich(t)
	spec := mustCron(t, "15,45 2,3 * * *")
	from := time.Date(2026, 3, 29, 0, 0, 0, 0, loc)
	got := spec.NextRuns(from, loc, 3)
	want := []time.Time{
		time.Date(2026, 3, 29, 3, 15, 0, 0, loc),
		time.Date(2026, 3, 29, 3, 45, 0, 0, loc),
		time.Date(2026, 3, 30, 2, 15, 0, 0, loc),
	}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("NextRuns = %v, want %v", got, want)
	}
}

// A drawn day of the month is one every month has: "once a month" never skips one.
func TestResolveTemplateDrawsADayEveryMonthHas(t *testing.T) {
	for seed := uint64(0); seed < 200; seed++ {
		spec, err := resolve12("0 9 ~ * *", time.UTC, time.Now(), rand.New(rand.NewPCG(seed, 5)))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if d := spec.daysOfMonth[0]; d > 28 {
			t.Fatalf("seed %d drew day %d", seed, d)
		}
	}
}

// 29 February and 1 March are neighbours only in a leap year, which may be years away.
func TestMinGapReachesALeapYear(t *testing.T) {
	spec := mustCron(t, "0 0,23 1,29 2,3 *")
	from := time.Date(2028, 4, 1, 0, 0, 0, 0, time.UTC) // the next 29 February is in 2032
	if got := spec.MinGap(from, time.UTC); got != time.Hour {
		t.Fatalf("MinGap = %v, want 1h (29 Feb 23:00 to 1 Mar 00:00)", got)
	}
	if _, err := resolve12("0 0,23 1,29 2,3 *", time.UTC, from, rand.New(rand.NewPCG(1, 1))); !errors.Is(err, ErrTooOften) {
		t.Fatalf("err = %v, want ErrTooOften", err)
	}
}

// A date and a weekday are neighbours only in some years: the 2nd of June is a Sunday in 2030, 31 July to 1 August
// is Monday to Tuesday in 2028, and 29 February is a Tuesday in 2028 and then not before 2056.
func TestMinGapSeesADateMeetAWeekday(t *testing.T) {
	for expr, from := range map[string]time.Time{
		"0 0,23 2 6 1":       time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC),
		"0 0,23 */2 7,8 1,2": time.Date(2028, 9, 1, 0, 0, 0, 0, time.UTC),
		"0 0,23 29 2 1":      time.Date(2028, 4, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got := mustCron(t, expr).MinGap(from, time.UTC); got != time.Hour {
			t.Errorf("MinGap(%q) = %v, want 1h", expr, got)
		}
	}
}

func TestNextRunsCount(t *testing.T) {
	spec := mustCron(t, "0 9 * * *")
	for _, n := range []int{-1, 0} {
		if got := spec.NextRuns(time.Now(), time.UTC, n); len(got) != 0 {
			t.Errorf("NextRuns(%d) = %v, want none", n, got)
		}
	}
	// A count nobody could hold costs nothing for a schedule that never runs.
	if got := mustCron(t, "0 0 31 2 *").NextRuns(time.Now(), time.UTC, 1<<40); len(got) != 0 {
		t.Errorf("NextRuns of a schedule that never runs = %v", got)
	}
}

func TestSignedNumbersAreRefused(t *testing.T) {
	for _, expr := range []string{"+5 9 * * *", "5 +9 * * *", "*/+5 * * * *", "-5 9 * * *", "1-+5 9 * * *"} {
		if _, err := ParseCron(expr); err == nil {
			t.Errorf("ParseCron(%q) accepted a signed number", expr)
		}
	}
	if ValidTemplate("+5~9 * * * *") {
		t.Error("ValidTemplate accepted a signed number")
	}
}

func TestLoadLocation(t *testing.T) {
	if loc, err := LoadLocation("UTC"); err != nil || loc != time.UTC {
		t.Fatalf("UTC = %v, %v", loc, err)
	}
	for _, name := range []string{"localtime", "posixrules", "Factory"} {
		if _, err := LoadLocation(name); !errors.Is(err, ErrZone) {
			t.Errorf("LoadLocation(%q) err = %v, want ErrZone", name, err)
		}
	}
	if loc, err := LoadLocation(" "); err != nil || loc != time.UTC {
		t.Fatalf("empty name = %v, %v, want UTC", loc, err)
	}
	if loc, err := LoadLocation(" Europe/Zurich "); err != nil || loc.String() != "Europe/Zurich" {
		t.Fatalf("Europe/Zurich = %v, %v", loc, err)
	}
	for _, name := range []string{"Local", "Mars/Olympus"} {
		if _, err := LoadLocation(name); !errors.Is(err, ErrZone) {
			t.Errorf("LoadLocation(%q) err = %v, want ErrZone", name, err)
		}
	}
}

func zurich(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatalf("load zone: %v", err)
	}
	return loc
}

func mustCron(t *testing.T, expr string) Spec {
	t.Helper()
	spec, err := ParseCron(expr)
	if err != nil {
		t.Fatalf("ParseCron(%q): %v", expr, err)
	}
	return spec
}

func TestParseCronRejectsBadExpressions(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "5-1 * * * *", "*/0 * * * *", "a * * * *"} {
		if _, err := ParseCron(expr); err == nil {
			t.Errorf("ParseCron(%q) accepted a bad expression", expr)
		}
	}
}

func TestNextWeekly(t *testing.T) {
	loc := zurich(t)
	spec := mustCron(t, "37 14 * * 4")
	// Sunday 25 Oct 2026, 10:00.
	from := time.Date(2026, 10, 25, 10, 0, 0, 0, loc)
	got := spec.NextRuns(from, loc, 3)
	want := []time.Time{
		time.Date(2026, 10, 29, 14, 37, 0, 0, loc),
		time.Date(2026, 11, 5, 14, 37, 0, 0, loc),
		time.Date(2026, 11, 12, 14, 37, 0, 0, loc),
	}
	if len(got) != 3 {
		t.Fatalf("NextRuns = %v", got)
	}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Errorf("run %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestNextIsStrictlyAfter(t *testing.T) {
	loc := zurich(t)
	spec := mustCron(t, "0 8 * * *")
	at := time.Date(2026, 10, 26, 8, 0, 0, 0, loc)
	if got := spec.Next(at, loc); !got.Equal(at.AddDate(0, 0, 1)) {
		t.Fatalf("Next(at a run) = %v, want the next day's", got)
	}
}

func TestNextDayOfMonthOrWeekday(t *testing.T) {
	loc := time.UTC
	// The 1st or any Monday, as cron combines restricted day fields.
	spec := mustCron(t, "0 9 1 * 1")
	from := time.Date(2026, 10, 27, 0, 0, 0, 0, loc) // a Tuesday
	got := spec.Next(from, loc)
	if want := time.Date(2026, 11, 1, 9, 0, 0, 0, loc); !got.Equal(want) {
		t.Fatalf("Next = %v, want %v", got, want)
	}
	if got = spec.Next(got, loc); !got.Equal(time.Date(2026, 11, 2, 9, 0, 0, 0, loc)) {
		t.Fatalf("Next after the 1st = %v, want Monday 2 Nov", got)
	}
}

func TestNextImpossibleDateIsZero(t *testing.T) {
	spec := mustCron(t, "0 0 31 2 *")
	if got := spec.Next(time.Now(), time.UTC); !got.IsZero() {
		t.Fatalf("Next = %v, want zero for 31 February", got)
	}
}

func TestNextSpringForwardSkipsToAValidInstant(t *testing.T) {
	loc := zurich(t)
	// 29 March 2026: 02:00 jumps to 03:00 in Zurich, so 02:30 does not exist.
	spec := mustCron(t, "30 2 * * *")
	from := time.Date(2026, 3, 28, 12, 0, 0, 0, loc)
	first := spec.Next(from, loc)
	if first.Day() != 29 || first.Hour() != 3 || first.Minute() != 30 {
		t.Fatalf("run on the switch day = %v, want 03:30 on 29 March", first)
	}
	second := spec.Next(first, loc)
	if want := time.Date(2026, 3, 30, 2, 30, 0, 0, loc); !second.Equal(want) {
		t.Fatalf("run after the switch = %v, want %v", second, want)
	}
}

func TestNextFallBackRunsOnce(t *testing.T) {
	loc := zurich(t)
	// 25 October 2026: 03:00 goes back to 02:00, so 02:30 happens twice.
	spec := mustCron(t, "30 2 * * *")
	from := time.Date(2026, 10, 24, 12, 0, 0, 0, loc)
	first := spec.Next(from, loc)
	second := spec.Next(first, loc)
	if first.Day() != 25 {
		t.Fatalf("first run = %v, want 25 October", first)
	}
	if second.Day() != 26 {
		t.Fatalf("second run = %v, want 26 October: 02:30 on the switch day runs once", second)
	}
}

func TestResolveTemplateDrawsFreeFields(t *testing.T) {
	loc := zurich(t)
	from := time.Date(2026, 10, 25, 10, 0, 0, 0, loc)
	rng := rand.New(rand.NewPCG(1, 2))
	spec, err := resolve12("~ 7~22 * * ~", loc, from, rng)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if len(spec.minutes) != 1 || len(spec.hours) != 1 || len(spec.weekdays) != 1 {
		t.Fatalf("resolved %q is not one weekly slot", spec)
	}
	if h := spec.hours[0]; h < 7 || h > 22 {
		t.Fatalf("hour %d outside 7~22", h)
	}
	// Same seed, same draw.
	again, _ := resolve12("~ 7~22 * * ~", loc, from, rand.New(rand.NewPCG(1, 2)))
	if again.String() != spec.String() {
		t.Fatalf("seeded draws differ: %q vs %q", again, spec)
	}
}

func TestResolveTemplateTwiceADayKeepsTwelveHours(t *testing.T) {
	loc := zurich(t)
	from := time.Date(2026, 10, 25, 10, 0, 0, 0, loc)
	for seed := uint64(0); seed < 20; seed++ {
		spec, err := resolve12("~ 7~10,19~22 * * *", loc, from, rand.New(rand.NewPCG(seed, 7)))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if spec.hours[1]-spec.hours[0] != 12 {
			t.Fatalf("seed %d: hours %v are not 12 apart", seed, spec.hours)
		}
	}
}

func TestResolveTemplateRejectsTooOften(t *testing.T) {
	loc := time.UTC
	from := time.Date(2026, 10, 25, 10, 0, 0, 0, loc)
	for _, template := range []string{"*/5 * * * *", "~ * * * *", "0 8,14 * * *", "0,30 9 * * *"} {
		_, err := resolve12(template, loc, from, rand.New(rand.NewPCG(3, 4)))
		if !errors.Is(err, ErrTooOften) {
			t.Errorf("ResolveTemplate(%q) err = %v, want ErrTooOften", template, err)
		}
	}
}

func TestResolveTemplateAcceptsTwelveHoursApart(t *testing.T) {
	if _, err := resolve12("0 8,20 * * *", time.UTC, time.Now(), rand.New(rand.NewPCG(1, 1))); err != nil {
		t.Fatalf("08:00 and 20:00 rejected: %v", err)
	}
}

func TestTwiceADayAcrossADaylightSavingSwitch(t *testing.T) {
	loc := zurich(t)
	// A week before 28 March 2027, when the night of the switch makes 20:00
	// to 08:00 last eleven hours of elapsed time.
	from := time.Date(2027, 3, 22, 12, 0, 0, 0, loc)
	if _, err := resolve12("0 8,20 * * *", loc, from, rand.New(rand.NewPCG(1, 1))); err != nil {
		t.Fatalf("08:00 and 20:00 rejected before spring forward: %v", err)
	}
	if _, err := resolve12("~ 7~10,19~22 * * *", loc, from, rand.New(rand.NewPCG(5, 6))); err != nil {
		t.Fatalf("twice a day rejected before spring forward: %v", err)
	}
	autumn := time.Date(2026, 10, 20, 12, 0, 0, 0, loc)
	if _, err := resolve12("0 8,20 * * *", loc, autumn, rand.New(rand.NewPCG(1, 1))); err != nil {
		t.Fatalf("08:00 and 20:00 rejected before fall back: %v", err)
	}
}

func TestResolveTemplateRedrawsADayThatNeverComes(t *testing.T) {
	// The end of February: a drawn 30th or 31st never runs; another draw does.
	for seed := uint64(0); seed < 40; seed++ {
		spec, err := resolve12("0 9 28~31 2 *", time.UTC, time.Now(), rand.New(rand.NewPCG(seed, 3)))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if d := spec.daysOfMonth[0]; d > 29 {
			t.Fatalf("seed %d drew day %d of February", seed, d)
		}
	}
}

func TestResolveTemplateNeverRunsAndSteppedDraws(t *testing.T) {
	if _, err := resolve12("0 9 30 2 *", time.UTC, time.Now(), rand.New(rand.NewPCG(1, 1))); !errors.Is(err, ErrNeverRuns) {
		t.Fatalf("30 February err = %v, want ErrNeverRuns", err)
	}
	if _, err := resolve12("0 9 1~5/2 * *", time.UTC, time.Now(), rand.New(rand.NewPCG(1, 1))); err == nil {
		t.Fatal("a stepped drawn range was drawn")
	}
	if ValidTemplate("0 9 1~5/2 * *") {
		t.Fatal("ValidTemplate accepted a stepped drawn range")
	}
}

func TestResolveTemplateRejectsBadTemplates(t *testing.T) {
	for _, template := range []string{"~ ~ ~", "~ 30~2 * * *", "0 0 31 2 *", "x * * * *"} {
		if _, err := resolve12(template, time.UTC, time.Now(), rand.New(rand.NewPCG(1, 1))); err == nil || errors.Is(err, ErrTooOften) {
			t.Errorf("ResolveTemplate(%q) err = %v, want a parse error", template, err)
		}
	}
}

func TestValidTemplate(t *testing.T) {
	for _, template := range []string{"~ 7~22 * * ~", "~ 6~10 * * 1", "~ 7~10,19~22 * * *", "0 9 1 * *", "~ ~ ~ * *"} {
		if !ValidTemplate(template) {
			t.Errorf("ValidTemplate(%q) = false", template)
		}
	}
	for _, template := range []string{"", "every week", "~ 7~22 * *", "~ 25 * * *", "~ 7~x * * *"} {
		if ValidTemplate(template) {
			t.Errorf("ValidTemplate(%q) = true", template)
		}
	}
}

func TestDescribe(t *testing.T) {
	cases := map[string]string{
		"37 14 * * 4":    "Weekly on Thursday at 14:37",
		"52 7 * * 1-5":   "Monday to Friday at 07:52",
		"5 19 * * *":     "Daily at 19:05",
		"12 8,20 * * *":  "Daily at 08:12 and 20:12",
		"14 10 4,19 * *": "Monthly on the 4th and 19th at 10:14",
		"0 9 * * 1,3":    "On Monday, Wednesday at 09:00",
		"0 9 1 1,7 *":    "Monthly on the 1st in Jan, Jul at 09:00",
		"0 9 1 * 1":      "On cron 0 9 1 * 1",
		"*/30 9 * * *":   "On cron */30 9 * * *",
		"0 9 2,3,11 * *": "Monthly on the 2nd and 3rd and 11th at 09:00",
		"0 9 1-31 * *":   "Daily at 09:00",
		"0 9 */2 * *":    "On cron 0 9 */2 * *",
		"0 9 1-31 * 1":   "On cron 0 9 1-31 * 1",
		"0 9 * * 0-7":    "Daily at 09:00",
		"0 9 */2 * 1":    "On cron 0 9 */2 * 1",
	}
	for expr, want := range cases {
		if got := mustCron(t, expr).Describe(); got != want {
			t.Errorf("Describe(%q) = %q, want %q", expr, got, want)
		}
	}
}

func TestSundayIsZeroOrSeven(t *testing.T) {
	a, b := mustCron(t, "0 9 * * 0"), mustCron(t, "0 9 * * 7")
	from := time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)
	if !a.Next(from, time.UTC).Equal(b.Next(from, time.UTC)) {
		t.Fatal("day of week 7 is not Sunday")
	}
}
