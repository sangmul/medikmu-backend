package domain

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Medicine is one current medicine of a patient: a line of a signed, not void prescription of the last 90 days.
type Medicine struct {
	Name           string
	Strength       string
	Detail         string // "5 mL, 3 times a day, after meals"
	Since          string // facility-local day of signing, YYYY-MM-DD
	EndsOn         string // empty when the duration is not a number of days, weeks or months
	Badge          string // new | active | as_needed
	PrescriptionID string
}

const dateLayout = "2006-01-02"

var durationRe = regexp.MustCompile(`^\s*(\d{1,3})\s*(day|days|hari|week|weeks|minggu|month|months|bulan)\b`)

// DurationDays reads durations such as "3 days", "2 weeks" or "1 month" (a month counts 30 days). ok is false for
// anything else ("As needed", "until finished").
func DurationDays(duration string) (days int, ok bool) {
	m := durationRe.FindStringSubmatch(strings.ToLower(duration))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n == 0 {
		return 0, false
	}
	switch m[2] {
	case "week", "weeks", "minggu":
		n *= 7
	case "month", "months", "bulan":
		n *= 30
	}
	return n, true
}

// AsNeeded reports whether the line is taken only when needed ("when wheezing", duration "As needed").
func AsNeeded(frequency, duration string) bool {
	d := strings.ToLower(strings.TrimSpace(duration))
	f := strings.ToLower(strings.TrimSpace(frequency))
	for _, s := range []string{d, f} {
		if strings.Contains(s, "as needed") || strings.Contains(s, "prn") || strings.Contains(s, "bila perlu") || strings.Contains(s, "jika perlu") {
			return true
		}
	}
	return strings.HasPrefix(f, "when ") || strings.HasPrefix(f, "if ") || strings.HasPrefix(f, "bila ") || strings.HasPrefix(f, "jika ")
}

// BuildMedicines turns the lines of signed prescriptions into the current-medicines list, in the order given. now
// decides the "new" badge.
func BuildMedicines(rows []MedicineRow, now time.Time) []Medicine {
	out := make([]Medicine, 0, len(rows))
	for _, r := range rows {
		it := r.Item
		m := Medicine{Name: it.Name, Strength: it.Strength, Since: r.SinceDate, PrescriptionID: r.PrescriptionID, Badge: BadgeActive}
		m.Detail = strings.TrimSpace(strings.Join(nonEmpty(it.Dose, it.Frequency), ", "))
		asNeeded := AsNeeded(it.Frequency, it.Duration)
		if days, ok := DurationDays(it.Duration); ok && !asNeeded {
			if since, err := time.Parse(dateLayout, r.SinceDate); err == nil {
				m.EndsOn = since.AddDate(0, 0, days).Format(dateLayout)
			}
		}
		switch {
		case now.Sub(r.SignedAt) < NewBadgeDays*24*time.Hour:
			m.Badge = BadgeNew
		case asNeeded:
			m.Badge = BadgeAsNeeded
		}
		out = append(out, m)
	}
	return out
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, strings.TrimSpace(p))
		}
	}
	return out
}
