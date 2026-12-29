package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"fmt"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/csvsafe"
)

// Page sizes of the due list.
const (
	defaultDueLimit = 20
	maxDueLimit     = 100
	dueBatch        = 100 // patients read from the store at a time
)

// DueQuery is GET /immunizations/due. Status is "", due or overdue; Vaccine a schedule code or vaccine name; Before a date.
type DueQuery struct {
	Status, Vaccine, Before, Cursor string
	Limit                           int
}

// DueRow is a child's dose that is due or overdue.
type DueRow struct {
	PatientID, PatientName, BirthDate string
	AgeMonths                         int
	Code, Vaccine, Dose, State, DueOn string
	DaysOverdue                       int
}

// DuePage is a page of the due list.
type DuePage struct {
	Rows []DueRow
	Next string // "" on the last page
}

func encodeDueCursor(key, id, code string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(key + "\x00" + id + "\x00" + code))
}

func decodeDueCursor(c string) (key, id string, idx int, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", "", 0, false
	}
	parts := strings.Split(string(raw), "\x00")
	if len(parts) != 3 || !uuidRe.MatchString(parts[1]) {
		return "", "", 0, false
	}
	for i, d := range domain.Schedule() {
		if d.Code == parts[2] {
			return parts[0], parts[1], i, true
		}
	}
	return "", "", 0, false
}

func daysBetween(a, b string) int {
	x, err1 := time.Parse(time.DateOnly, a)
	y, err2 := time.Parse(time.DateOnly, b)
	if err1 != nil || err2 != nil {
		return 0
	}
	return int(y.Sub(x).Hours() / 24)
}

// DueList lists the facility's children with a dose due or overdue, one row per child and dose, in patient-name order so the
// cursor is stable (admin, doctor, nurse). Uses the schedule rules of the per-patient view. Audited (counts only).
func (s *Service) DueList(ctx context.Context, actor authctx.Principal, q DueQuery) (DuePage, error) {
	if !actor.HasFacility() || !domain.CanRecord(actor.Role) {
		return DuePage{}, domain.ErrForbidden
	}
	f := map[string]string{}
	if q.Status != "" && q.Status != domain.StateDue && q.Status != domain.StateOverdue {
		f["status"] = "must be due or overdue"
	}
	vaccine := strings.ToLower(strings.TrimSpace(q.Vaccine))
	matches := func(d domain.ScheduleDose) bool {
		return vaccine == "" || strings.ToLower(d.Code) == vaccine || strings.ToLower(d.Vaccine) == vaccine
	}
	if vaccine != "" {
		found := false
		for _, d := range domain.Schedule() {
			found = found || matches(d)
		}
		if !found {
			f["vaccine"] = "must be a schedule code or a vaccine name"
		}
	}
	if q.Before != "" && !validDate(q.Before) {
		f["before"] = "format YYYY-MM-DD"
	}
	var afterKey, afterID string
	afterIdx := -1
	if q.Cursor != "" {
		var ok bool
		if afterKey, afterID, afterIdx, ok = decodeDueCursor(q.Cursor); !ok {
			f["cursor"] = "invalid"
		}
	}
	limit := q.Limit
	switch {
	case limit < 0:
		f["limit"] = "must be 1 to 100"
	case limit == 0:
		limit = defaultDueLimit
	case limit > maxDueLimit:
		limit = maxDueLimit
	}
	if len(f) > 0 {
		return DuePage{}, &domain.ValidationError{Fields: f}
	}

	today := s.today()
	minBirth := domain.AddMonths(today, -domain.DueMaxAgeMonths)
	rows := []DueRow{}
	keys := []string{} // cursor key of each row
loop:
	for {
		batch, err := s.store.Children(ctx, actor.FacilityID, minBirth, afterKey, afterID, dueBatch)
		if err != nil {
			return DuePage{}, err
		}
		for _, c := range batch {
			age := domain.AgeMonths(c.BirthDate, today)
			if age > domain.DueMaxAgeMonths {
				continue
			}
			for i, st := range domain.ScheduleFor(c.BirthDate, c.Records, today) {
				if c.PatientID == afterID && i <= afterIdx {
					continue
				}
				if (st.State != domain.StateDue && st.State != domain.StateOverdue) || (q.Status != "" && st.State != q.Status) || !matches(st.ScheduleDose) ||
					(q.Before != "" && st.DueOn >= q.Before) {
					continue
				}
				rows = append(rows, DueRow{PatientID: c.PatientID, PatientName: c.Name, BirthDate: c.BirthDate, AgeMonths: age, Code: st.Code, Vaccine: st.Vaccine, Dose: st.Dose,
					State: st.State, DueOn: st.DueOn, DaysOverdue: max(0, daysBetween(st.DueOn, today))})
				keys = append(keys, encodeDueCursor(c.SortKey, c.PatientID, st.Code))
				if len(rows) > limit {
					break loop
				}
			}
		}
		if len(batch) < dueBatch {
			break
		}
		last := batch[len(batch)-1]
		afterKey, afterID, afterIdx = last.SortKey, last.PatientID, len(domain.Schedule())
	}
	page := DuePage{Rows: rows}
	if len(rows) > limit {
		page.Rows, page.Next = rows[:limit], keys[limit-1]
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.read", "", "", map[string]any{"scope": "due", "rows": len(page.Rows)}); err != nil {
		return DuePage{}, err
	}
	return page, nil
}

var registerHeader = []string{"Date", "MRN", "Patient", "Birth date", "Sex", "Vaccine", "Dose", "Batch no", "Expiry", "Site", "Vaccinator", "Reaction"}

func sexLabel(s string) string {
	switch s {
	case "F":
		return "Female"
	case "M":
		return "Male"
	}
	return "Unknown"
}

// doseCells is the vaccine and dose columns of a dose: schedule name and dose, or the custom name.
func doseCells(code, custom string) (vaccine, dose string) {
	for _, d := range domain.Schedule() {
		if d.Code == code {
			return d.Vaccine, d.Dose
		}
	}
	if custom != "" {
		return custom, "Custom"
	}
	return code, ""
}

// exportRange checks the caller and the date range of an export: doctor and admin, both dates required, at most 366 days.
func exportRange(actor authctx.Principal, from, to string) error {
	if !actor.HasFacility() || !domain.CanExport(actor.Role) {
		return domain.ErrForbidden
	}
	f := map[string]string{}
	if !validDate(from) {
		f["from"] = "format YYYY-MM-DD"
	}
	if !validDate(to) {
		f["to"] = "format YYYY-MM-DD"
	}
	if len(f) == 0 && (to < from || daysBetween(from, to) > 365) {
		f["to"] = "harus setelah from, maksimal 366 hari"
	}
	if len(f) > 0 {
		return &domain.ValidationError{Fields: f}
	}
	return nil
}

// ExportRegister is GET /reports/immunization-register.csv: doses given from the first date to the second, both included, at most
// 366 days (doctor, admin). Voided doses and reaction notes are left out. Audited.
func (s *Service) ExportRegister(ctx context.Context, actor authctx.Principal, from, to string) ([]byte, error) {
	if err := exportRange(actor, from, to); err != nil {
		return nil, err
	}
	rows, err := s.store.Register(ctx, actor.FacilityID, from, to)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(registerHeader)
	for _, r := range rows {
		vaccine, dose := doseCells(r.Code, r.Custom)
		reaction := ""
		if r.Reaction != nil {
			reaction = r.Reaction.Severity
		}
		_ = w.Write([]string{r.Date, csvsafe.Cell(r.MRN), csvsafe.Cell(r.PatientName), r.BirthDate, sexLabel(r.Sex), csvsafe.Cell(vaccine), dose, csvsafe.Cell(r.BatchNo), r.Expiry, r.Site,
			csvsafe.Cell(r.Vaccinator), reaction})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.export.register", "", "", map[string]any{"from": from, "to": to, "rows": len(rows)}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
