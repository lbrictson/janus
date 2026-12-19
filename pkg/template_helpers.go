package pkg

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// initials returns up to two upper-case letters for an avatar, taken from the
// part of an email address before the @ (e.g. "jane.doe@x.com" -> "JD").
func initials(email string) string {
	local, _, _ := strings.Cut(email, "@")
	parts := strings.FieldsFunc(local, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == '+'
	})
	out := ""
	for _, p := range parts {
		out += strings.ToUpper(p[:1])
		if len(out) == 2 {
			return out
		}
	}
	if len(out) == 1 && len(parts[0]) > 1 {
		out += strings.ToUpper(parts[0][1:2])
	}
	if out == "" {
		return "?"
	}
	return out
}

var cronWeekdays = []string{"Sundays", "Mondays", "Tuesdays", "Wednesdays", "Thursdays", "Fridays", "Saturdays", "Sundays"}

// describeCron turns common standard cron expressions into plain English
// ("Every 15 minutes", "Daily at 3:00 AM"). Anything it does not recognise is
// returned unchanged, so the raw expression is always a safe fallback.
func describeCron(expr string) string {
	expr = strings.TrimSpace(expr)
	switch expr {
	case "":
		return ""
	case "@hourly":
		return "Hourly"
	case "@daily", "@midnight":
		return "Daily at 12:00 AM"
	case "@weekly":
		return "Sundays at 12:00 AM"
	case "@monthly":
		return "Monthly on the 1st at 12:00 AM"
	case "@yearly", "@annually":
		return "Yearly on Jan 1 at 12:00 AM"
	}
	if every, ok := strings.CutPrefix(expr, "@every "); ok {
		if d, err := time.ParseDuration(every); err == nil {
			return "Every " + d.String()
		}
		return expr
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return expr
	}
	minute, hour, dom, month, dow := f[0], f[1], f[2], f[3], f[4]
	if month != "*" {
		return expr
	}

	// Every N minutes / every minute
	if hour == "*" && dom == "*" && dow == "*" {
		if minute == "*" {
			return "Every minute"
		}
		if n, ok := strings.CutPrefix(minute, "*/"); ok {
			if v, err := strconv.Atoi(n); err == nil && v > 0 {
				return pluralEvery(v, "minute")
			}
		}
		if m, err := strconv.Atoi(minute); err == nil && m >= 0 && m < 60 {
			if m == 0 {
				return "Hourly"
			}
			return fmt.Sprintf("Hourly at :%02d", m)
		}
		return expr
	}

	// Every N hours
	if n, ok := strings.CutPrefix(hour, "*/"); ok && dom == "*" && dow == "*" {
		v, err := strconv.Atoi(n)
		m, err2 := strconv.Atoi(minute)
		if err == nil && err2 == nil && v > 0 && m >= 0 && m < 60 {
			if m == 0 {
				return pluralEvery(v, "hour")
			}
			return fmt.Sprintf("%s at :%02d", pluralEvery(v, "hour"), m)
		}
		return expr
	}

	at, ok := clockTime(hour, minute)
	if !ok {
		return expr
	}
	switch {
	case dom == "*" && dow == "*":
		return "Daily at " + at
	case dom == "*" && dow == "1-5":
		return "Weekdays at " + at
	case dom == "*":
		if d, err := strconv.Atoi(dow); err == nil && d >= 0 && d <= 7 {
			return cronWeekdays[d] + " at " + at
		}
	case dow == "*":
		if d, err := strconv.Atoi(dom); err == nil && d >= 1 && d <= 31 {
			return fmt.Sprintf("Monthly on the %s at %s", ordinal(d), at)
		}
	}
	return expr
}

func pluralEvery(n int, unit string) string {
	if n == 1 {
		return "Every " + unit
	}
	return fmt.Sprintf("Every %d %ss", n, unit)
}

func clockTime(hour, minute string) (string, bool) {
	h, err := strconv.Atoi(hour)
	if err != nil || h < 0 || h > 23 {
		return "", false
	}
	m, err := strconv.Atoi(minute)
	if err != nil || m < 0 || m > 59 {
		return "", false
	}
	return time.Date(2000, 1, 1, h, m, 0, 0, time.UTC).Format("3:04 PM"), true
}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

// friendlyDuration formats a run time in milliseconds: "320ms", "9.8s", "42s", "2m 05s", "1h 02m".
func friendlyDuration(ms int64) string {
	switch {
	case ms < 0:
		return ""
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 10_000:
		return strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64) + "s"
	case ms < 60_000:
		return fmt.Sprintf("%ds", ms/1000)
	case ms < 3_600_000:
		return fmt.Sprintf("%dm %02ds", ms/60_000, (ms%60_000)/1000)
	default:
		return fmt.Sprintf("%dh %02dm", ms/3_600_000, (ms%3_600_000)/60_000)
	}
}

// friendlyClock formats a timestamp for tables: "Today, 5:26 PM", "Dec 15, 9:02 AM",
// or with the year when it is not this year.
func friendlyClock(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	now := time.Now().In(t.Location())
	y, m, d := t.Date()
	ny, nm, nd := now.Date()
	switch {
	case y == ny && m == nm && d == nd:
		return "Today, " + t.Format("3:04 PM")
	case y == ny:
		return t.Format("Jan 2, 3:04 PM")
	default:
		return t.Format("Jan 2 2006, 3:04 PM")
	}
}
