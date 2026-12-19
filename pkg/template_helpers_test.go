package pkg

import "testing"

func TestDescribeCron(t *testing.T) {
	cases := map[string]string{
		"":             "",
		"* * * * *":    "Every minute",
		"*/15 * * * *": "Every 15 minutes",
		"*/1 * * * *":  "Every minute",
		"0 * * * *":    "Hourly",
		"30 * * * *":   "Hourly at :30",
		"0 */6 * * *":  "Every 6 hours",
		"15 */2 * * *": "Every 2 hours at :15",
		"0 3 * * *":    "Daily at 3:00 AM",
		"30 14 * * *":  "Daily at 2:30 PM",
		"0 0 * * *":    "Daily at 12:00 AM",
		"0 9 * * 1-5":  "Weekdays at 9:00 AM",
		"0 1 * * 0":    "Sundays at 1:00 AM",
		"0 1 * * 7":    "Sundays at 1:00 AM",
		"0 8 1 * *":    "Monthly on the 1st at 8:00 AM",
		"0 8 22 * *":   "Monthly on the 22nd at 8:00 AM",
		"0 8 13 * *":   "Monthly on the 13th at 8:00 AM",
		"@daily":       "Daily at 12:00 AM",
		"@every 1h30m": "Every 1h30m0s",
		"0 8 1 1 *":    "0 8 1 1 *",
		"0 8,20 * * *": "0 8,20 * * *",
		"5 4 * * 1,3":  "5 4 * * 1,3",
		"not a cron":   "not a cron",
		"61 3 * * *":   "61 3 * * *",
		" 0 3 * * * ":  "Daily at 3:00 AM",
	}
	for in, want := range cases {
		if got := describeCron(in); got != want {
			t.Errorf("describeCron(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInitials(t *testing.T) {
	cases := map[string]string{
		"admin@localhost":      "AD",
		"jane.doe@example.com": "JD",
		"a@b.c":                "A",
		"":                     "?",
		"x_y_z@q":              "XY",
	}
	for in, want := range cases {
		if got := initials(in); got != want {
			t.Errorf("initials(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFriendlyDuration(t *testing.T) {
	cases := map[int64]string{
		0:         "0ms",
		320:       "320ms",
		9800:      "9.8s",
		59_999:    "59s",
		42_300:    "42s",
		125_000:   "2m 05s",
		3_720_000: "1h 02m",
		-1:        "",
	}
	for in, want := range cases {
		if got := friendlyDuration(in); got != want {
			t.Errorf("friendlyDuration(%d) = %q, want %q", in, got, want)
		}
	}
}
