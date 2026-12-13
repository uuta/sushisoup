package prwatcher

import (
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pytext"
)

// parseTimestamp implements datetime.fromisoformat's calendar/week dates,
// basic/extended times, arbitrary single separator and fractional UTC offsets.
// Python datetime precision is microseconds; naive inputs are UTC.
func parseTimestamp(value any) (time.Time, bool) {
	if t, ok := value.(time.Time); ok {
		return t.UTC().Truncate(time.Microsecond), true
	}
	s, ok := value.(string)
	if !ok {
		return time.Time{}, false
	}
	s = strings.ReplaceAll(pytext.Strip(s), "Z", "+00:00")
	date, n, ok := isoDate(s)
	if !ok {
		return time.Time{}, false
	}
	if len(s) == n {
		return date, true
	}
	rest := []rune(s[n:])
	if len(rest) < 2 {
		return time.Time{}, false
	}
	clock := string(rest[1:])
	zoneAt := strings.IndexAny(clock, "+-")
	offset := time.Duration(0)
	if zoneAt >= 0 {
		z := clock[zoneAt+1:]
		sign := clock[zoneAt]
		clock = clock[:zoneAt]
		h, m, sec, micro, ok := isoClock(z, true)
		if !ok {
			return time.Time{}, false
		}
		offset = time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second + time.Duration(micro)*time.Microsecond
		if offset >= 24*time.Hour {
			return time.Time{}, false
		}
		if sign == '-' {
			offset = -offset
		}
	}
	h, m, sec, micro, ok := isoClock(clock, false)
	if !ok {
		return time.Time{}, false
	}
	t := date.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second + time.Duration(micro)*time.Microsecond - offset)
	return t, t.Year() >= 1 && t.Year() <= 9999
}

func decimal(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, e := strconv.Atoi(s)
	return n, e == nil
}
func isoDate(s string) (time.Time, int, bool) {
	bad := func() (time.Time, int, bool) { return time.Time{}, 0, false }
	if len(s) < 7 {
		return bad()
	}
	year, ok := decimal(s[:4])
	if !ok || year < 1 {
		return bad()
	}
	pos := 4
	extended := s[pos] == '-'
	if extended {
		pos++
	}
	if s[pos] == 'W' {
		pos++
		if len(s) < pos+2 {
			return bad()
		}
		week, ok := decimal(s[pos : pos+2])
		if !ok || week < 1 || week > 53 {
			return bad()
		}
		pos += 2
		day := 1
		if extended && len(s) > pos && s[pos] == '-' {
			pos++
			if len(s) <= pos {
				return bad()
			}
			day, ok = decimal(s[pos : pos+1])
			pos++
		} else if !extended && len(s) > pos && s[pos] >= '0' && s[pos] <= '9' {
			day, ok = decimal(s[pos : pos+1])
			pos++
		}
		if !ok || day < 1 || day > 7 {
			return bad()
		}
		jan4 := time.Date(year, 1, 4, 0, 0, 0, 0, time.UTC)
		monday := jan4.AddDate(0, 0, -(int(jan4.Weekday())+6)%7)
		date := monday.AddDate(0, 0, (week-1)*7+day-1)
		y, w := date.ISOWeek()
		if y != year || w != week || date.Year() > 9999 {
			return bad()
		}
		return date, pos, true
	}
	if len(s) < pos+2 {
		return bad()
	}
	month, ok := decimal(s[pos : pos+2])
	if !ok {
		return bad()
	}
	pos += 2
	if extended {
		if len(s) <= pos || s[pos] != '-' {
			return bad()
		}
		pos++
	}
	if len(s) < pos+2 {
		return bad()
	}
	day, ok := decimal(s[pos : pos+2])
	if !ok {
		return bad()
	}
	pos += 2
	date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if int(date.Month()) != month || date.Day() != day || date.Year() != year {
		return bad()
	}
	return date, pos, true
}
func isoClock(s string, offset bool) (h, m, sec, micro int, ok bool) {
	main, fraction, hasFraction := strings.Cut(strings.ReplaceAll(s, ",", "."), ".")
	if hasFraction {
		if fraction == "" {
			return
		}
		for _, c := range fraction {
			if c < '0' || c > '9' {
				return
			}
		}
		padded := fraction + "000000"
		micro, _ = decimal(padded[:6])
	}
	parts := strings.Split(main, ":")
	if len(parts) == 1 {
		if len(main) != 2 && len(main) != 4 && len(main) != 6 {
			return
		}
		parts = []string{main[:2]}
		if len(main) >= 4 {
			parts = append(parts, main[2:4])
		}
		if len(main) == 6 {
			parts = append(parts, main[4:])
		}
	}
	if len(parts) > 3 {
		return
	}
	// Python 3.14 fromisoformat accepts fractions only on seconds.
	if hasFraction && len(parts) != 3 {
		return
	}
	values := []int{0, 0, 0}
	for i, p := range parts {
		if len(p) != 2 {
			return
		}
		v, valid := decimal(p)
		if !valid {
			return
		}
		values[i] = v
	}
	h, m, sec = values[0], values[1], values[2]
	ok = offset || (h < 24 && m < 60 && sec < 60) || (h == 24 && m == 0 && sec == 0 && micro == 0)
	return
}
