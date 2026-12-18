package domain

import (
	"fmt"
	"strings"
	"time"
)

// ScheduleVersion identifies the schedule content; clients cache by it.
const ScheduleVersion = "buku-kia-2024"

// OverdueAfterMonths: a dose is overdue three months after it fell due.
const OverdueAfterMonths = 3

// ScheduleDose is one dose of the national childhood schedule (Buku KIA 2024, "Imunisasi Dasar Bayi dan Baduta"), with the
// age in months it falls due. Japanese encephalitis is not listed on purpose (endemic areas only): record it as custom.
type ScheduleDose struct {
	Code, Vaccine, Dose string
	DueMonths           int
	After               string // the dose before it that must be given first
	MinGapMonths        int    // months between this dose and the one before
	ProtectsAgainst     string
}

const (
	pHepB  = "Hepatitis B"
	pBCG   = "Tuberculosis (TB)"
	pPolio = "Polio"
	pDPT   = "Hepatitis B, meningitis, pneumonia, diphtheria, whooping cough, tetanus"
	pPCV   = "Pneumonia, meningitis and ear infections caused by pneumococcus"
	pRota  = "Severe diarrhoea caused by rotavirus"
	pMR    = "Measles and rubella"
)

// Schedule is the routine infant schedule. Vaccine names stay as the web uses them so stock lots keep matching.
func Schedule() []ScheduleDose {
	return []ScheduleDose{
		{"hb0", "Hepatitis B", "Birth dose", 0, "", 0, pHepB},
		{"bcg", "BCG", "Single dose", 1, "", 0, pBCG},
		{"polio1", "Polio (oral)", "Dose 1", 1, "", 0, pPolio},
		{"dpt1", "DPT-HB-Hib", "Dose 1", 2, "", 0, pDPT},
		{"polio2", "Polio (oral)", "Dose 2", 2, "polio1", 1, pPolio},
		{"pcv1", "PCV", "Dose 1", 2, "", 0, pPCV},
		{"rota1", "Rotavirus", "Dose 1", 2, "", 0, pRota},
		{"dpt2", "DPT-HB-Hib", "Dose 2", 3, "dpt1", 1, pDPT},
		{"polio3", "Polio (oral)", "Dose 3", 3, "polio2", 1, pPolio},
		{"pcv2", "PCV", "Dose 2", 3, "pcv1", 1, pPCV},
		{"rota2", "Rotavirus", "Dose 2", 3, "rota1", 1, pRota},
		{"dpt3", "DPT-HB-Hib", "Dose 3", 4, "dpt2", 1, pDPT},
		{"polio4", "Polio (oral)", "Dose 4", 4, "polio3", 1, pPolio},
		{"ipv1", "Polio (injection, IPV)", "Dose 1", 4, "", 0, pPolio},
		{"rota3", "Rotavirus", "Dose 3", 4, "rota2", 1, pRota},
		{"mr1", "Measles-rubella (MR)", "Dose 1", 9, "", 0, pMR},
		{"ipv2", "Polio (injection, IPV)", "Dose 2", 9, "ipv1", 1, pPolio},
		{"pcv3", "PCV", "Booster", 12, "pcv2", 6, pPCV},
		{"dpt4", "DPT-HB-Hib", "Booster", 18, "dpt3", 6, pDPT},
		{"mr2", "Measles-rubella (MR)", "Booster", 18, "mr1", 6, pMR},
	}
}

// Dose states.
const (
	StateGiven    = "given"
	StateDue      = "due"
	StateOverdue  = "overdue"
	StateUpcoming = "upcoming"
	StateBlocked  = "blocked"
)

// Sites of an injection.
var Sites = []string{"Left thigh", "Right thigh", "Left upper arm", "Right upper arm", "Oral"}

// DoseName is "Vaccine, dose" for a schedule code, else the custom name or the code.
func DoseName(code, custom string) string {
	for _, s := range Schedule() {
		if s.Code == code {
			return s.Vaccine + ", " + strings.ToLower(s.Dose)
		}
	}
	if custom != "" {
		return custom
	}
	return code
}

// AddMonths adds months to a YYYY-MM-DD date the way the web does (JavaScript's setUTCMonth): a day that does not exist in
// the target month rolls into the next one (31 January plus one month is 3 March, or 2 March in a leap year). "" on a bad date.
func AddMonths(iso string, n int) string {
	d, err := time.Parse(time.DateOnly, iso)
	if err != nil {
		return ""
	}
	return d.AddDate(0, n, 0).Format(time.DateOnly)
}

// AgeMonths is the age in whole months on a day; a birth date in the future counts as 0.
func AgeMonths(dob, on string) int {
	b, err1 := time.Parse(time.DateOnly, dob)
	o, err2 := time.Parse(time.DateOnly, on)
	if err1 != nil || err2 != nil {
		return 0
	}
	m := (o.Year()-b.Year())*12 + int(o.Month()) - int(b.Month())
	if o.Day() < b.Day() {
		m--
	}
	return max(0, m)
}

// Status is one dose of the schedule for one child.
type Status struct {
	ScheduleDose
	State  string
	Record *Record
	DueOn  string
	Reason string
}

// ScheduleFor works out the state of every scheduled dose for a child born on dob, from their non-voided records, on a day.
// It is the one function behind the staff view, the patient app, the due list and the Home card.
func ScheduleFor(dob string, records []Record, today string) []Status {
	byCode := map[string]*Record{}
	for i := range records {
		r := &records[i]
		if r.Void != nil || r.Code == CodeCustom {
			continue
		}
		if cur, ok := byCode[r.Code]; !ok || r.Date < cur.Date {
			byCode[r.Code] = r
		}
	}
	sched := Schedule()
	out := make([]Status, len(sched))
	for i, d := range sched {
		st := Status{ScheduleDose: d, DueOn: AddMonths(dob, d.DueMonths)}
		prior := byCode[d.After]
		switch {
		case byCode[d.Code] != nil:
			st.State, st.Record = StateGiven, byCode[d.Code]
		case d.After != "" && prior == nil:
			st.State = StateUpcoming
			if today >= st.DueOn {
				st.State = StateBlocked
			}
			st.Reason = DoseName(d.After, "") + " comes first."
		case prior != nil && d.MinGapMonths > 0 && AddMonths(prior.Date, d.MinGapMonths) > today:
			st.State = StateBlocked
			plural := "s"
			if d.MinGapMonths == 1 {
				plural = ""
			}
			st.Reason = fmt.Sprintf("Wait until %s: at least %d month%s after the last dose.", AddMonths(prior.Date, d.MinGapMonths), d.MinGapMonths, plural)
		case today < st.DueOn:
			st.State = StateUpcoming
		case today > AddMonths(st.DueOn, OverdueAfterMonths):
			st.State = StateOverdue
		default:
			st.State = StateDue
		}
		out[i] = st
	}
	return out
}
