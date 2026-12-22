// Package service implements the emergency room use cases (#70). Roles are checked here, not only in the handler, and reading or
// changing a case writes an audit row (fail closed: a failed audit fails the request). Audit metadata carries ids and levels only.
package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the use cases.
type Service struct {
	store    domain.Store
	patients domain.Patients
	staff    domain.Staff
	audit    audit.Recorder
	now      func() time.Time
	loc      *time.Location
	meds     domain.MedStore // ER medication and charges (#71); nil until WithMedication
	pharm    domain.Pharmacy
	bill     domain.Billing
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, patients domain.Patients, staff domain.Staff, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, patients: patients, staff: staff, audit: rec, now: time.Now, loc: domain.Jakarta()}
	for _, o := range opts {
		o(s)
	}
	return s
}

var (
	allRoles    = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin, domain.RoleStaff}
	clinical    = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin}
	bedside     = []string{domain.RoleDoctor, domain.RoleNurse}
	doctorOnly  = []string{domain.RoleDoctor}
	exportRoles = []string{domain.RoleDoctor, domain.RoleAdmin}
)

func gate(a authctx.Principal, roles []string) error {
	if !a.HasFacility() {
		return domain.ErrForbidden
	}
	for _, r := range roles {
		if a.Role == r {
			return nil
		}
	}
	return domain.ErrForbidden
}

func (s *Service) rec(ctx context.Context, a authctx.Principal, action, caseID, patientID string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "er_case",
		ResourceID: caseID, PatientID: patientID, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) name(ctx context.Context, a authctx.Principal) (string, error) {
	n, err := s.staff.Name(ctx, a.FacilityID, a.UserID)
	if err != nil {
		return "", fmt.Errorf("staff: %w", err)
	}
	if n == "" {
		return "Staff", nil
	}
	return n, nil
}

func fail(field, msg string) error {
	return &domain.ValidationError{Fields: map[string]string{field: msg}}
}

func validID(id string) error {
	if !uuidRe.MatchString(id) {
		return domain.ErrCaseNotFound
	}
	return nil
}

// View is a case with the values the server computes from the clock.
type View struct {
	Case          domain.Case
	Waited        int
	OverTarget    bool
	ReviewOverdue bool
	Ahead         []domain.Ahead
}

// RowView is a list row with the same computed values.
type RowView struct {
	domain.Row
	Waited     int
	OverTarget bool
}

func (s *Service) view(c domain.Case) View {
	now := s.now()
	w := domain.WaitedMinutes(c.ArrivedAt, c.SeenAt, now)
	v := View{Case: c, Waited: w, OverTarget: domain.OverTarget(c.Status, c.Triage, w)}
	if c.Status == domain.Observation && c.ReviewAt != nil && now.After(*c.ReviewAt) {
		v.ReviewOverdue = true
		for _, r := range c.Readings {
			if !r.At.Before(*c.ReviewAt) {
				v.ReviewOverdue = false
				break
			}
		}
	}
	return v
}

func (s *Service) rowViews(rows []domain.Row, hideComplaint bool) []RowView {
	now := s.now()
	out := make([]RowView, len(rows))
	for i, r := range rows {
		w := domain.WaitedMinutes(r.ArrivedAt, r.SeenAt, now)
		if hideComplaint {
			r.Complaint = ""
		}
		out[i] = RowView{Row: r, Waited: w, OverTarget: domain.OverTarget(r.Status, r.Triage, w)}
	}
	return out
}

// RegisterInput is POST /emergency/cases.
type RegisterInput struct {
	PatientID, Name, Age, Sex string
	Arrival, Complaint        string
	Triage                    int
	Reading                   *domain.Reading
}

// Register opens a case.
func (s *Service) Register(ctx context.Context, a authctx.Principal, in RegisterInput) (View, error) {
	if err := gate(a, allRoles); err != nil {
		return View{}, err
	}
	in.Complaint = strings.TrimSpace(in.Complaint)
	in.Name = strings.TrimSpace(in.Name)
	in.Age = strings.TrimSpace(in.Age)
	if len([]rune(in.Complaint)) < 3 {
		return View{}, domain.ErrComplaint
	}
	if in.PatientID == "" && in.Name == "" {
		return View{}, domain.ErrNameRequired
	}
	if in.Sex == "" {
		in.Sex = domain.SexUnknown
	}
	f := map[string]string{}
	if !domain.ValidLevel(in.Triage) {
		f["triage"] = "antara 1 dan 5"
	}
	if !domain.ValidArrival(in.Arrival) {
		f["arrival"] = "walk_in, ambulance, referred_by_another_facility atau brought_by_police"
	}
	if !domain.ValidSex(in.Sex) {
		f["sex"] = "F, M atau unknown"
	}
	var first *domain.Reading
	if in.Reading != nil && !in.Reading.Empty() {
		if err := domain.CheckReading(*in.Reading); err != nil {
			var ve *domain.ValidationError
			switch {
			case errors.As(err, &ve):
				for k, v := range ve.Fields {
					f[k] = v
				}
			case errors.Is(err, domain.ErrBPIncomplete):
				f["bp_dia"] = "isi bp_sys dan bp_dia bersamaan"
			}
		}
		first = in.Reading
	}
	if len(f) > 0 {
		return View{}, &domain.ValidationError{Fields: f}
	}
	if first != nil {
		if h := domain.HintFor(*first); domain.TooLow(in.Triage, h) {
			return View{}, &domain.TriageTooLowError{Hint: *h}
		}
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	now := s.now()
	n := domain.NewCase{PatientID: in.PatientID, Name: in.Name, Age: in.Age, Sex: in.Sex, Arrival: in.Arrival, Complaint: in.Complaint, Triage: in.Triage,
		First: first, By: a.UserID, ByName: by, Now: now, Year: now.In(s.loc).Year()}
	if in.PatientID != "" {
		if !uuidRe.MatchString(in.PatientID) {
			return View{}, domain.ErrPatientNotFound
		}
		p, err := s.patients.Snapshot(ctx, a.FacilityID, a.UserID, a.Role, in.PatientID)
		if err != nil {
			return View{}, err
		}
		n.Name, n.Age, n.Sex = p.Name, p.Age, normSex(p.Sex)
	}
	if first != nil {
		first.At, first.By = now, by
	}
	c, err := s.store.Register(ctx, a.FacilityID, n)
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.arrival", c.ID, c.PatientID, map[string]any{"triage": c.Triage, "arrival": c.Arrival}); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

func normSex(s string) string {
	if s == "F" || s == "M" {
		return s
	}
	return domain.SexUnknown
}

// ListQuery is GET /emergency/cases.
type ListQuery struct {
	Status, Date, Q string
	Triage          string
	Limit           int
	Cursor          string
}

// Page is a page of rows.
type Page struct {
	Rows []RowView
	Next string
}

func (s *Service) dayRange(date string) (time.Time, time.Time, error) {
	d, err := time.ParseInLocation("2006-01-02", date, s.loc)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return d, d.AddDate(0, 0, 1), nil
}

// List returns cases; reception sees the queue without the complaint.
func (s *Service) List(ctx context.Context, a authctx.Principal, q ListQuery) (Page, error) {
	if err := gate(a, allRoles); err != nil {
		return Page{}, err
	}
	f := domain.ListFilter{Statuses: domain.ActiveStatuses, Q: strings.TrimSpace(q.Q), Limit: q.Limit, Cursor: q.Cursor}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}
	if q.Status != "" {
		f.Statuses = nil
		for _, st := range strings.Split(q.Status, ",") {
			st = strings.TrimSpace(st)
			if !domain.ValidStatus(st) {
				return Page{}, fail("status", "waiting, in_treatment, observation, discharged atau referred")
			}
			f.Statuses = append(f.Statuses, st)
		}
	}
	if q.Date != "" {
		from, to, err := s.dayRange(q.Date)
		if err != nil {
			return Page{}, fail("date", "format YYYY-MM-DD")
		}
		f.From, f.To = &from, &to
	}
	if q.Triage != "" {
		n, err := strconv.Atoi(q.Triage)
		if err != nil || !domain.ValidLevel(n) {
			return Page{}, fail("triage", "antara 1 dan 5")
		}
		f.Triage = n
	}
	rows, next, err := s.store.List(ctx, a.FacilityID, f)
	if err != nil {
		return Page{}, err
	}
	if err := s.rec(ctx, a, "emergency.list", "", "", map[string]any{"count": len(rows)}); err != nil {
		return Page{}, err
	}
	return Page{Rows: s.rowViews(rows, a.Role == domain.RoleStaff), Next: next}, nil
}

// Queue is the waiting list in queue order.
func (s *Service) Queue(ctx context.Context, a authctx.Principal) ([]RowView, error) {
	if err := gate(a, clinical); err != nil {
		return nil, err
	}
	rows, err := s.store.Queue(ctx, a.FacilityID)
	if err != nil {
		return nil, err
	}
	if err := s.rec(ctx, a, "emergency.list", "", "", map[string]any{"count": len(rows), "queue": true}); err != nil {
		return nil, err
	}
	return s.rowViews(rows, false), nil
}

// Beds lists the observation beds.
func (s *Service) Beds(ctx context.Context, a authctx.Principal) ([]domain.Bed, error) {
	if err := gate(a, clinical); err != nil {
		return nil, err
	}
	return s.store.Beds(ctx, a.FacilityID)
}

// Get returns a case.
func (s *Service) Get(ctx context.Context, a authctx.Principal, id string) (View, error) {
	if err := gate(a, clinical); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	c, err := s.store.Get(ctx, a.FacilityID, id)
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.read", c.ID, c.PatientID, nil); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

// LinkPatient identifies an unknown patient as a registered one.
func (s *Service) LinkPatient(ctx context.Context, a authctx.Principal, id, patientID string) (View, error) {
	if err := gate(a, allRoles); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	if _, err := s.store.Get(ctx, a.FacilityID, id); err != nil {
		return View{}, err
	}
	if !uuidRe.MatchString(patientID) {
		return View{}, domain.ErrPatientNotFound
	}
	p, err := s.patients.Snapshot(ctx, a.FacilityID, a.UserID, a.Role, patientID)
	if err != nil {
		return View{}, err
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	c, err := s.store.LinkPatient(ctx, a.FacilityID, id, domain.Ident{PatientID: p.PatientID, Name: p.Name, Age: p.Age, Sex: normSex(p.Sex)}, by, s.now())
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.identify", c.ID, c.PatientID, nil); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

// Start takes a waiting patient in. Urgent cases still waiting are returned as a warning, never as a block.
func (s *Service) Start(ctx context.Context, a authctx.Principal, id string) (View, error) {
	if err := gate(a, bedside); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	c, ahead, err := s.store.StartTreatment(ctx, a.FacilityID, id, a.UserID, by, s.now())
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.start", c.ID, c.PatientID, map[string]any{"urgent_ahead": len(ahead)}); err != nil {
		return View{}, err
	}
	v := s.view(c)
	v.Ahead = ahead
	return v, nil
}

// ReadingResult is a stored reading and the hint it calls for.
type ReadingResult struct {
	Reading domain.Reading
	Hint    *domain.Hint
}

// AddReading records vital signs. The hint is returned only when it is more urgent than the case's level; it never changes the case.
func (s *Service) AddReading(ctx context.Context, a authctx.Principal, id string, r domain.Reading) (ReadingResult, error) {
	if err := gate(a, bedside); err != nil {
		return ReadingResult{}, err
	}
	if err := validID(id); err != nil {
		return ReadingResult{}, err
	}
	r.Note = strings.TrimSpace(r.Note)
	if r.Empty() {
		return ReadingResult{}, domain.ErrNoReadings
	}
	if err := domain.CheckReading(r); err != nil {
		return ReadingResult{}, err
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return ReadingResult{}, err
	}
	r.At, r.By = s.now(), by
	stored, triage, err := s.store.AddReading(ctx, a.FacilityID, id, r)
	if err != nil {
		return ReadingResult{}, err
	}
	res := ReadingResult{Reading: stored}
	if h := domain.HintFor(stored); h != nil && h.Level < triage {
		res.Hint = h
	}
	if err := s.rec(ctx, a, "emergency.reading", id, "", nil); err != nil {
		return ReadingResult{}, err
	}
	return res, nil
}

// AddNote appends a note; allowed after the case is closed.
func (s *Service) AddNote(ctx context.Context, a authctx.Principal, id, text string) (domain.Note, error) {
	if err := gate(a, bedside); err != nil {
		return domain.Note{}, err
	}
	if err := validID(id); err != nil {
		return domain.Note{}, err
	}
	text = strings.TrimSpace(text)
	if len([]rune(text)) < 2 {
		return domain.Note{}, fail("text", "minimal 2 karakter")
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return domain.Note{}, err
	}
	n, err := s.store.AddNote(ctx, a.FacilityID, id, domain.Note{At: s.now(), By: by, Text: text})
	if err != nil {
		return domain.Note{}, err
	}
	if err := s.rec(ctx, a, "emergency.note", id, "", nil); err != nil {
		return domain.Note{}, err
	}
	return n, nil
}

// ChangeTriage sets a new level with a reason.
func (s *Service) ChangeTriage(ctx context.Context, a authctx.Principal, id string, level int, reason string) (View, error) {
	if err := gate(a, bedside); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	reason = strings.TrimSpace(reason)
	f := map[string]string{}
	if !domain.ValidLevel(level) {
		f["level"] = "antara 1 dan 5"
	}
	if len([]rune(reason)) < 3 {
		f["reason"] = "minimal 3 karakter"
	}
	if len(f) > 0 {
		return View{}, &domain.ValidationError{Fields: f}
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	c, err := s.store.ChangeTriage(ctx, a.FacilityID, id, level, reason, by, s.now())
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.triage", c.ID, c.PatientID, map[string]any{"level": level}); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

func minutesOK(field string, n int) error {
	if n < 10 || n > 480 {
		return fail(field, "antara 10 dan 480 menit")
	}
	return nil
}

// Observe moves an in-treatment case to an observation bed.
func (s *Service) Observe(ctx context.Context, a authctx.Principal, id, bed string, reviewIn int) (View, error) {
	if err := gate(a, bedside); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	bed = strings.TrimSpace(bed)
	if bed == "" {
		return View{}, fail("bed", "wajib diisi")
	}
	if err := minutesOK("review_in_minutes", reviewIn); err != nil {
		return View{}, err
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	c, err := s.store.StartObservation(ctx, a.FacilityID, id, bed, reviewIn, by, s.now())
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.observation", c.ID, c.PatientID, map[string]any{"bed": c.Bed}); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

// Review schedules the next review of an observed case.
func (s *Service) Review(ctx context.Context, a authctx.Principal, id string, in int) (View, error) {
	if err := gate(a, bedside); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	if err := minutesOK("in_minutes", in); err != nil {
		return View{}, err
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	c, err := s.store.ScheduleReview(ctx, a.FacilityID, id, in, by, s.now())
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.review", c.ID, c.PatientID, nil); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

// CloseInput is POST /emergency/cases/{id}/close.
type CloseInput struct{ Kind, Text, Destination, Transport string }

// Close discharges or refers a case. Doctors only.
func (s *Service) Close(ctx context.Context, a authctx.Principal, id string, in CloseInput) (View, error) {
	if err := gate(a, doctorOnly); err != nil {
		return View{}, err
	}
	if err := validID(id); err != nil {
		return View{}, err
	}
	if in.Kind != domain.Discharged && in.Kind != domain.Referred {
		return View{}, fail("kind", "discharged atau referred")
	}
	in.Text, in.Destination, in.Transport = strings.TrimSpace(in.Text), strings.TrimSpace(in.Destination), strings.TrimSpace(in.Transport)
	if len([]rune(in.Text)) < 3 {
		return View{}, domain.ErrTextRequired
	}
	if in.Kind == domain.Referred {
		if in.Destination == "" {
			return View{}, domain.ErrDestination
		}
		if in.Transport == "" {
			return View{}, domain.ErrTransport
		}
	} else {
		in.Destination, in.Transport = "", ""
	}
	by, err := s.name(ctx, a)
	if err != nil {
		return View{}, err
	}
	c, err := s.store.Close(ctx, a.FacilityID, id, domain.CloseRecord{Kind: in.Kind, Text: in.Text, Destination: in.Destination, Transport: in.Transport, ByName: by, Now: s.now()})
	if err != nil {
		return View{}, err
	}
	if err := s.rec(ctx, a, "emergency.close", c.ID, c.PatientID, map[string]any{"kind": in.Kind}); err != nil {
		return View{}, err
	}
	return s.view(c), nil
}

// Summary is the day's numbers; the date defaults to today in Asia/Jakarta.
func (s *Service) Summary(ctx context.Context, a authctx.Principal, date string) (domain.Summary, error) {
	if err := gate(a, clinical); err != nil {
		return domain.Summary{}, err
	}
	if date == "" {
		date = s.now().In(s.loc).Format("2006-01-02")
	}
	from, to, err := s.dayRange(date)
	if err != nil {
		return domain.Summary{}, fail("date", "format YYYY-MM-DD")
	}
	return s.store.Summary(ctx, a.FacilityID, from, to)
}

var csvHeader = []string{"Number", "Arrived", "Name", "Age", "Sex", "Arrival", "Complaint", "Triage", "Seen", "Waited (min)", "Outcome", "Destination", "Closed", "Medicines given"}

// safe stops a spreadsheet from running a cell as a formula.
func safe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func sexLabel(s string) string {
	switch s {
	case "F":
		return "Female"
	case "M":
		return "Male"
	}
	return "Unknown"
}

// ExportRegister is GET /emergency/register.csv: arrivals from the first date to the second, both included, at most 366 days.
func (s *Service) ExportRegister(ctx context.Context, a authctx.Principal, from, to string) ([]byte, error) {
	if err := gate(a, exportRoles); err != nil {
		return nil, err
	}
	f, _, err := s.dayRange(from)
	if err != nil {
		return nil, fail("from", "format YYYY-MM-DD")
	}
	t, end, err := s.dayRange(to)
	if err != nil {
		return nil, fail("to", "format YYYY-MM-DD")
	}
	if t.Before(f) || t.Sub(f) > 365*24*time.Hour {
		return nil, fail("to", "harus setelah from, maksimal 366 hari")
	}
	rows, err := s.store.Export(ctx, a.FacilityID, f, end)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(csvHeader)
	ts := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.In(s.loc).Format("2006-01-02 15:04")
	}
	for _, r := range rows {
		c := r.Case
		waited := ""
		if c.SeenAt != nil {
			waited = strconv.Itoa(domain.WaitedMinutes(c.ArrivedAt, c.SeenAt, *c.SeenAt))
		}
		outcome, dest := "", ""
		if c.Outcome != nil {
			outcome, dest = strings.ToUpper(c.Outcome.Kind[:1])+c.Outcome.Kind[1:], c.Outcome.Destination
		}
		_ = w.Write([]string{safe(c.Number), ts(&c.ArrivedAt), safe(c.Name), safe(c.Age), sexLabel(c.Sex), domain.ArrivalLabel(c.Arrival), safe(c.Complaint),
			strconv.Itoa(c.Triage), ts(c.SeenAt), waited, outcome, safe(dest), ts(c.ClosedAt), safe(r.Medicines)})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	if err := s.rec(ctx, a, "emergency.export.register", "", "", map[string]any{"from": from, "to": to, "rows": len(rows)}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
