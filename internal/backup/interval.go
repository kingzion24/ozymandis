package backup

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errNoInterval = errors.New("backup: that schedule does not run often enough to say when it is late")

// LongestGap is the longest a schedule goes between two runs, which is what makes
// a backup late. A schedule for weekdays has its longest gap over the weekend.
//
// Worked out by looking at three years of days, not by a formula: months differ,
// and a day of the month and a day of the week in one expression mean either.
func LongestGap(schedule string) (time.Duration, error) {
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return 0, errNoInterval
	}
	minutes, err1 := cronSet(fields[0], 0, 59, nil)
	hours, err2 := cronSet(fields[1], 0, 23, nil)
	days, err3 := cronSet(fields[2], 1, 31, nil)
	months, err4 := cronSet(fields[3], 1, 12, monthNames)
	weekdays, err5 := cronSet(fields[4], 0, 7, dayNames)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return 0, err
	}
	if weekdays[7] {
		weekdays[0] = true
	}
	anyDay, anyWeekday := unrestricted(fields[2]), unrestricted(fields[4])

	var times []int // minutes into the day
	for h := range 24 {
		for m := range 60 {
			if hours[h] && minutes[m] {
				times = append(times, h*60+m)
			}
		}
	}

	var longest time.Duration
	var last time.Time
	var runs int
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 3 * 366 {
		day := start.AddDate(0, 0, i)
		inMonth, inWeek := days[day.Day()], weekdays[int(day.Weekday())]
		fires := inMonth && inWeek
		if !anyDay && !anyWeekday {
			fires = inMonth || inWeek
		}
		if !fires || !months[int(day.Month())] {
			continue
		}
		for _, m := range times {
			at := day.Add(time.Duration(m) * time.Minute)
			if runs > 0 {
				longest = max(longest, at.Sub(last))
			}
			last, runs = at, runs+1
		}
	}
	if runs < 2 {
		return 0, errNoInterval
	}
	return longest, nil
}

var (
	monthNames = []string{"", "JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
	dayNames   = []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
)

func unrestricted(field string) bool { return strings.HasPrefix(field, "*") || field == "?" }

// cronSet reads one field: numbers, names, ranges, lists and steps.
func cronSet(field string, lo, hi int, names []string) (map[int]bool, error) {
	set := map[int]bool{}
	value := func(s string) (int, error) {
		if i := slices.Index(names, strings.ToUpper(s)); i >= 0 && s != "" {
			return i, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < lo || n > hi {
			return 0, errNoInterval
		}
		return n, nil
	}
	for _, part := range strings.Split(field, ",") {
		span, stepText, stepped := strings.Cut(part, "/")
		step := 1
		if stepped {
			var err error
			if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
				return nil, errNoInterval
			}
		}
		from, to := lo, hi
		if span != "*" && span != "?" {
			first, second, isRange := strings.Cut(span, "-")
			var err error
			if from, err = value(first); err != nil {
				return nil, err
			}
			switch {
			case isRange:
				if to, err = value(second); err != nil {
					return nil, err
				}
			case !stepped:
				to = from
			}
		}
		for n := from; n <= to; n += step {
			set[n] = true
		}
	}
	return set, nil
}
