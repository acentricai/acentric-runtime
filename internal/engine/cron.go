package engine

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type cronField struct {
	allowed [60]bool
}

type cronExpr struct {
	min   cronField // 0-59
	hour  cronField // 0-23
	dom   cronField // 1-31
	month cronField // 1-12
	dow   cronField // 0-6 (Sunday=0)
}

// ValidateCronExpression checks that expr is a valid 5-field cron expression and tz is a valid IANA zone.
func ValidateCronExpression(expr, tz string) error {
	if _, err := parseCron(expr); err != nil {
		return err
	}
	if tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("invalid timezone %q: %w", tz, err)
		}
	}
	return nil
}

// NextCronRun computes the next matching timestamp strictly after `after` in `tz` (default UTC).
func NextCronRun(expr, tz string, after time.Time) (time.Time, error) {
	c, err := parseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc := time.UTC
	if tz != "" {
		loc, err = time.LoadLocation(tz)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid timezone %q: %w", tz, err)
		}
	}

	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	// Allow up to 5 years so valid leap-day expressions (e.g. "0 0 29 2 *") find their next run
	// while impossible dates (e.g. "0 0 31 2 *") still terminate promptly.
	limit := t.AddDate(5, 0, 0)
	for !t.After(limit) {
		if !c.month.allowed[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.dom.allowed[t.Day()] || !c.dow.allowed[int(t.Weekday())] {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.hour.allowed[t.Hour()] {
			// Advance in loc (not UTC Truncate) so non-whole-hour zones like Asia/Kolkata land on :00.
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !c.min.allowed[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("no matching run within 5 years for cron %q", expr)
}

func parseCron(expr string) (cronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronExpr{}, fmt.Errorf("cron expression must have 5 fields, got %d", len(fields))
	}
	var out cronExpr
	var err error
	if out.min, err = parseCronField(fields[0], 0, 59); err != nil {
		return cronExpr{}, fmt.Errorf("minute: %w", err)
	}
	if out.hour, err = parseCronField(fields[1], 0, 23); err != nil {
		return cronExpr{}, fmt.Errorf("hour: %w", err)
	}
	if out.dom, err = parseCronField(fields[2], 1, 31); err != nil {
		return cronExpr{}, fmt.Errorf("day-of-month: %w", err)
	}
	if out.month, err = parseCronField(fields[3], 1, 12); err != nil {
		return cronExpr{}, fmt.Errorf("month: %w", err)
	}
	if out.dow, err = parseCronField(fields[4], 0, 7); err != nil {
		return cronExpr{}, fmt.Errorf("day-of-week: %w", err)
	}
	if out.dow.allowed[7] {
		out.dow.allowed[0] = true
		out.dow.allowed[7] = false
	}
	return out, nil
}

func parseCronField(spec string, minVal, maxVal int) (cronField, error) {
	var f cronField
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return f, fmt.Errorf("empty cron segment")
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			lhs, rhs, _ := strings.Cut(part, "/")
			s, err := strconv.Atoi(rhs)
			if err != nil || s <= 0 {
				return f, fmt.Errorf("invalid step %q", rhs)
			}
			step = s
			rangePart = lhs
		}

		lo, hi := minVal, maxVal
		if rangePart != "*" {
			if strings.Contains(rangePart, "-") {
				aStr, bStr, _ := strings.Cut(rangePart, "-")
				a, err1 := strconv.Atoi(aStr)
				b, err2 := strconv.Atoi(bStr)
				if err1 != nil || err2 != nil || a < minVal || b > maxVal || a > b {
					return f, fmt.Errorf("invalid range %q", rangePart)
				}
				lo, hi = a, b
			} else {
				v, err := strconv.Atoi(rangePart)
				if err != nil || v < minVal || v > maxVal {
					return f, fmt.Errorf("value %q out of bounds [%d..%d]", rangePart, minVal, maxVal)
				}
				lo = v
				if !strings.Contains(part, "/") {
					hi = v
				}
			}
		}

		for i := lo; i <= hi; i += step {
			f.allowed[i] = true
		}
	}
	return f, nil
}
