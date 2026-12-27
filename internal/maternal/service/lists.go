package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Page sizes of the pregnancy list.
const (
	defaultListLimit = 20
	maxListLimit     = 100
	listBatch        = 100 // pregnancies read from the store at a time
)

// ListQuery is GET /pregnancies. OnlyOverdue keeps the pregnancies with anc_overdue.
type ListQuery struct {
	OnlyOverdue bool
	Cursor      string
	Limit       int
}

// ListRow is an active pregnancy with its antenatal follow-up.
type ListRow struct {
	Pregnancy       domain.Pregnancy
	Week, Trimester int
	Visits          int
	LastVisit       string // "" when none
	ANCOverdue      bool
}

// ListPage is a page of the pregnancy list.
type ListPage struct {
	Rows []ListRow
	Next string // "" on the last page
}

func encodeListCursor(lmp, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(lmp + "\x00" + id))
}

func decodeListCursor(c string) (lmp, id string, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", "", false
	}
	lmp, id, ok = strings.Cut(string(raw), "\x00")
	return lmp, id, ok && uuidRe.MatchString(id) && domain.ValidDate(lmp)
}

// ListActive lists the facility's active pregnancies, nearest due date first (admin, doctor, nurse). Audited.
func (s *Service) ListActive(ctx context.Context, a authctx.Principal, q ListQuery) (ListPage, error) {
	if err := staff(a); err != nil {
		return ListPage{}, err
	}
	f := map[string]string{}
	var afterLMP, afterID string
	if q.Cursor != "" {
		var ok bool
		if afterLMP, afterID, ok = decodeListCursor(q.Cursor); !ok {
			f["cursor"] = "invalid"
		}
	}
	limit := q.Limit
	switch {
	case limit < 0:
		f["limit"] = "must be 1 to 100"
	case limit == 0:
		limit = defaultListLimit
	case limit > maxListLimit:
		limit = maxListLimit
	}
	if len(f) > 0 {
		return ListPage{}, &domain.ValidationError{Fields: f}
	}
	today := s.Today()
	rows := []ListRow{}
loop:
	for {
		batch, err := s.store.ActivePregnancies(ctx, a.FacilityID, afterLMP, afterID, listBatch)
		if err != nil {
			return ListPage{}, err
		}
		for _, b := range batch {
			week := domain.WeeksOn(b.LMP, today)
			booked := b.CreatedAt.In(wib).Format("2006-01-02")
			overdue := domain.ANCOverdue(week, b.Visits, b.LastVisit, booked, today)
			if q.OnlyOverdue && !overdue {
				continue
			}
			rows = append(rows, ListRow{Pregnancy: b.Pregnancy, Week: week, Trimester: domain.Trimester(week), Visits: b.Visits, LastVisit: b.LastVisit, ANCOverdue: overdue})
			if len(rows) > limit {
				break loop
			}
		}
		if len(batch) < listBatch {
			break
		}
		last := batch[len(batch)-1]
		afterLMP, afterID = last.LMP, last.ID
	}
	page := ListPage{Rows: rows}
	if len(rows) > limit {
		last := rows[limit-1].Pregnancy
		page.Rows, page.Next = rows[:limit], encodeListCursor(last.LMP, last.ID)
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.read", "", "", map[string]any{"scope": "list", "rows": len(page.Rows)}); err != nil {
		return ListPage{}, err
	}
	return page, nil
}

var ancRegisterHeader = []string{"Date", "MRN", "Patient", "Birth date", "LMP", "Due date", "Gravida", "Para", "Visit no", "Weeks", "Weight kg", "BP", "LILA cm", "Fundal cm", "FHR", "Hb", "Td", "Risks"}

// safeCell stops a spreadsheet from running a cell as a formula.
func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func numCell(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

func intCell(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

// ExportAntenatalRegister is GET /reports/antenatal-register.csv: antenatal visits from the first date to the second, both included,
// at most 366 days (doctor, admin). Visit notes are left out. Audited.
func (s *Service) ExportAntenatalRegister(ctx context.Context, a authctx.Principal, from, to string) ([]byte, error) {
	if !a.HasFacility() || (a.Role != "doctor" && a.Role != "admin") {
		return nil, domain.ErrForbidden
	}
	f := map[string]string{}
	if !domain.ValidDate(from) {
		f["from"] = "format YYYY-MM-DD"
	}
	if !domain.ValidDate(to) {
		f["to"] = "format YYYY-MM-DD"
	}
	if len(f) == 0 && (to < from || domain.DaysBetween(from, to) > 365) {
		f["to"] = "harus setelah from, maksimal 366 hari"
	}
	if len(f) > 0 {
		return nil, &domain.ValidationError{Fields: f}
	}
	rows, err := s.store.AncRegister(ctx, a.FacilityID, from, to)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(ancRegisterHeader)
	for _, r := range rows {
		bp := ""
		if r.BPSys != nil && r.BPDia != nil {
			bp = fmt.Sprintf("%d/%d", *r.BPSys, *r.BPDia)
		}
		td := "No"
		if r.Td {
			td = "Yes"
		}
		_ = w.Write([]string{r.Date, safeCell(r.MRN), safeCell(r.PatientName), r.BirthDate, r.LMP, domain.DueDate(r.LMP), strconv.Itoa(r.Gravida), strconv.Itoa(r.Para),
			strconv.Itoa(r.VisitNo), strconv.Itoa(r.Weeks), numCell(r.WeightKg), bp, numCell(r.LilaCm), numCell(r.FundalCm), intCell(r.FHR), numCell(r.Hb), td,
			safeCell(strings.Join(r.Risks, "; "))})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.export.antenatal_register", "", "", map[string]any{"from": from, "to": to, "rows": len(rows)}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
