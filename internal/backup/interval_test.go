package backup

import (
	"testing"
	"time"
)

func TestLongestGap(t *testing.T) {
	const day = 24 * time.Hour
	for schedule, want := range map[string]time.Duration{
		"17 3 * * *":      day,
		"0 */6 * * *":     6 * time.Hour,
		"*/15 * * * *":    15 * time.Minute,
		"0 1,13 * * *":    12 * time.Hour,
		"0 1,4 * * *":     21 * time.Hour,
		"0 3 * * 1-5":     3 * day, // over the weekend
		"0 3 * * MON,thu": 4 * day,
		"0 3 * * 7":       7 * day,
		"0 3 1 * *":       31 * day,
		"0 3 31 * *":      61 * day, // March and May, with April in between
		"0 3 1 JAN *":     366 * day,
		"0 3 1,15 * SUN":  7 * day, // either one
		"30 2 */2 * *":    2 * day,
		"5/20 0 * * *":    23*time.Hour + 20*time.Minute,
	} {
		got, err := LongestGap(schedule)
		if err != nil || got != want {
			t.Errorf("%q: %s (%v), want %s", schedule, got, err, want)
		}
	}
	for _, schedule := range []string{"", "nightly", "0 3 30 2 *", "99 3 * * *", "0 3 * * someday", "*/0 * * * *"} {
		if got, err := LongestGap(schedule); err == nil {
			t.Errorf("%q: %s, want an error", schedule, got)
		}
	}
}
