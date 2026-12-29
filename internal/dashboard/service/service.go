// Package service turns the raw numbers into one view per role. It is read-only; each call writes one audit row.
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/dashboard/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// CacheTTL is how long a view is reused for the same facility, user and view: counts only.
const CacheTTL = 30 * time.Second

// Service computes the dashboards.
type Service struct {
	store   domain.Store
	audit   audit.Recorder
	revenue domain.Revenue
	inpat   domain.Inpatient
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	body []byte
	etag string
	at   time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithRevenue adds the money collected today to the clinic view (without it the section is null).
func WithRevenue(r domain.Revenue) Option { return func(s *Service) { s.revenue = r } }

// WithInpatient adds the 7-day admissions and discharges chart to the hospital view (without it the section is null).
func WithInpatient(i domain.Inpatient) Option { return func(s *Service) { s.inpat = i } }

// WithClock replaces the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service.
func New(store domain.Store, au audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, audit: au, now: time.Now, cache: map[string]cached{}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Query is the request.
type Query struct {
	View     string // optional override
	DoctorID string // admin with view=doctor
	Date     string // optional; only today is supported
}

// Result is a rendered view: the JSON body and its ETag.
type Result struct {
	Body []byte
	ETag string
}

// Roles that see a dashboard, and the view each one gets.
func defaultView(role, kind string) (string, bool) {
	switch role {
	case "doctor":
		return domain.ViewDoctor, true
	case "nurse", "staff":
		return domain.ViewQueue, true
	case "pharmacist":
		return domain.ViewPharmacy, true
	case "admin":
		switch kind {
		case domain.KindHospital:
			return domain.ViewHospital, true
		case domain.KindPharmacy:
			return domain.ViewPharmacy, true
		case domain.KindSolo:
			// The owner of a solo practice is its doctor too (ADR 0010: a second, doctor membership).
			return domain.ViewDoctor, true
		}
		return domain.ViewClinic, true
	}
	return "", false // finance: its dashboard belongs to billing
}

// chooseView applies the override rules: the default for everyone; an admin may also look at the doctor and queue views.
func chooseView(role, kind, asked string) (string, error) {
	def, ok := defaultView(role, kind)
	if !ok {
		return "", domain.ErrForbidden
	}
	switch asked {
	case "", def:
		return def, nil
	case domain.ViewDoctor, domain.ViewQueue:
		if role == "admin" {
			return asked, nil
		}
		return "", domain.ErrForbidden
	case domain.ViewClinic:
		if role == "admin" && kind == domain.KindSolo {
			return asked, nil // the owner's default is the doctor view; the clinic numbers stay one parameter away
		}
		return "", domain.ErrForbidden
	case domain.ViewPharmacy, domain.ViewHospital:
		return "", domain.ErrForbidden
	}
	return "", &domain.ValidationError{Fields: map[string]string{"view": "unknown view"}}
}

// Stats returns the view for the caller. It is served from a 30 second cache per facility, user, view and doctor; the audit row
// is written on every call, cached or not.
func (s *Service) Stats(ctx context.Context, a authctx.Principal, q Query) (Result, error) {
	if !a.HasFacility() {
		return Result{}, domain.ErrFacilityNotSet
	}
	fac, err := s.store.Facility(ctx, a.FacilityID)
	if err != nil {
		return Result{}, err
	}
	view, err := chooseView(a.Role, fac.Kind, q.View)
	if err != nil {
		return Result{}, err
	}
	loc, err := time.LoadLocation(fac.Timezone)
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	now := s.now()
	today := now.In(loc).Format("2006-01-02")
	if q.Date != "" {
		if _, err := time.Parse("2006-01-02", q.Date); err != nil {
			return Result{}, &domain.ValidationError{Fields: map[string]string{"date": "must be YYYY-MM-DD"}}
		}
		if q.Date != today {
			return Result{}, &domain.ValidationError{Fields: map[string]string{"date": "only today is supported"}}
		}
	}
	doctor := a.UserID
	selfDoctor := false
	if view == domain.ViewDoctor && a.Role == "admin" && (q.DoctorID == "" || q.DoctorID == a.UserID) {
		// An admin who also holds the doctor membership (the owner of a solo practice, ADR 0010) looks at their own day.
		if selfDoctor, err = s.store.IsDoctor(ctx, a.FacilityID, a.UserID); err != nil {
			return Result{}, err
		}
	}
	if selfDoctor {
		doctor = a.UserID
	} else if view == domain.ViewDoctor && a.Role == "admin" {
		if q.DoctorID == "" {
			return Result{}, &domain.ValidationError{Fields: map[string]string{"doctor_id": "required for view=doctor"}}
		}
		ok, err := s.store.IsDoctor(ctx, a.FacilityID, q.DoctorID)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{}, domain.ErrDoctorNotFound
		}
		doctor = q.DoctorID
	}
	meta := map[string]any{"view": view}
	if view == domain.ViewDoctor {
		meta["doctor_id"] = doctor
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "dashboard.read", Resource: "dashboard", Metadata: meta}); err != nil {
		return Result{}, fmt.Errorf("audit dashboard read: %w", err)
	}
	key := a.FacilityID + "|" + a.UserID + "|" + view + "|" + doctor
	s.mu.Lock()
	if c, ok := s.cache[key]; ok && now.Sub(c.at) < CacheTTL && now.Sub(c.at) >= 0 {
		s.mu.Unlock()
		return Result{Body: c.body, ETag: c.etag}, nil
	}
	s.mu.Unlock()

	start := time.Date(now.In(loc).Year(), now.In(loc).Month(), now.In(loc).Day(), 0, 0, 0, 0, loc)
	w := domain.Window{Date: today, From: start, To: start.AddDate(0, 0, 1), Loc: loc, Now: now}
	var out map[string]any
	switch view {
	case domain.ViewDoctor:
		out, err = s.doctor(ctx, a.FacilityID, doctor, w)
	case domain.ViewQueue:
		out, err = s.queue(ctx, a, w)
	case domain.ViewClinic:
		out, err = s.clinic(ctx, a.FacilityID, fac, w)
	case domain.ViewPharmacy:
		out, err = s.pharmacy(ctx, a.FacilityID, w)
	case domain.ViewHospital:
		out, err = s.hospital(ctx, a.FacilityID, w)
	}
	if err != nil {
		return Result{}, err
	}
	out["view"], out["date"], out["timezone"], out["generated_at"] = view, today, loc.String(), now.UTC().Format(time.RFC3339)
	body, err := json.Marshal(out)
	if err != nil {
		return Result{}, fmt.Errorf("encode dashboard: %w", err)
	}
	sum := sha256.Sum256(body)
	c := cached{body: body, etag: `"` + hex.EncodeToString(sum[:8]) + `"`, at: now}
	s.mu.Lock()
	s.cache[key] = c
	if len(s.cache) > 2000 { // never grow without bound: drop expired entries
		for k, v := range s.cache {
			if now.Sub(v.at) >= CacheTTL {
				delete(s.cache, k)
			}
		}
	}
	s.mu.Unlock()
	return Result{Body: c.body, ETag: c.etag}, nil
}

func pct(now, before int) any {
	if before <= 0 {
		return nil
	}
	return int(math.Round(100 * float64(now-before) / float64(before)))
}

func (s *Service) doctor(ctx context.Context, fac, doc string, w domain.Window) (map[string]any, error) {
	st, err := s.store.Doctor(ctx, fac, doc, w)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"patients_today": st.PatientsToday, "seen": st.Seen, "left": st.PatientsToday - st.Seen,
		"lab_results_to_review": map[string]any{"total": st.LabTotal, "abnormal": st.LabAbnormal},
		"notes_to_sign":         map[string]any{"total": st.NotesTotal, "older_than_today": st.NotesOlderToday},
		"next_patient":          nil, "in_room_visit_id": nil,
	}
	if n := st.Next; n != nil {
		mins := int(math.Round(n.StartsAt.Sub(w.Now).Minutes()))
		if mins < 0 {
			mins = 0
		}
		out["next_patient"] = map[string]any{"visit_id": n.VisitID, "patient_name": n.PatientName, "time": n.StartsAt.In(w.Loc).Format("15:04"), "status": n.Status, "minutes_until": mins}
	}
	if st.InRoomVisitID != "" {
		out["in_room_visit_id"] = st.InRoomVisitID
	}
	week := make([]map[string]any, len(st.Week))
	for i, d := range st.Week {
		week[i] = map[string]any{"date": d.Date, "count": d.Count}
	}
	out["week"] = week
	top := make([]map[string]any, len(st.TopDiagnoses))
	for i, d := range st.TopDiagnoses {
		var code any
		if d.Code != "" {
			code = d.Code
		}
		top[i] = map[string]any{"code": code, "title": d.Title, "count": d.Count}
	}
	out["top_diagnoses_month"] = top
	return out, nil
}

func (s *Service) queue(ctx context.Context, a authctx.Principal, w domain.Window) (map[string]any, error) {
	st, err := s.store.Queue(ctx, a.FacilityID, w, a.Role != "staff")
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"still_to_arrive": st.StillToArrive, "waiting": st.Waiting, "at_lab": st.AtLab, "vitals_needed": st.VitalsNeeded, "seen_today": st.SeenToday,
		"lab_worklist": map[string]any{"pending": st.LabPending, "urgent": st.LabUrgent, "patient_waiting": st.LabPatientWaiting},
	}, nil
}

// LoadPct is the heuristic of the issue: five waiting patients per doctor on duty is a full load.
func LoadPct(waiting, doctors int) int {
	if doctors < 1 {
		doctors = 1
	}
	v := int(math.Round(100 * float64(waiting) / float64(doctors*5)))
	if v > 100 {
		return 100
	}
	return v
}

// State is a doctor's state now.
func State(d domain.DoctorDay) string {
	switch {
	case d.InRoom:
		return "in_room"
	case !d.HasHours || d.OnLeave:
		return "off_today"
	case d.InGap:
		return "break"
	}
	return "waiting"
}

func onDuty(ds []domain.DoctorDay) (on, scheduled int, bySpecialty map[string]int) {
	bySpecialty = map[string]int{}
	for _, d := range ds {
		if !d.HasHours || d.OnLeave {
			continue
		}
		scheduled++
		if d.InHours || d.InRoom {
			on++
			bySpecialty[d.Specialty]++
		}
	}
	return on, scheduled, bySpecialty
}

func (s *Service) clinic(ctx context.Context, fac string, f domain.Facility, w domain.Window) (map[string]any, error) {
	st, err := s.store.Clinic(ctx, fac, w)
	if err != nil {
		return nil, err
	}
	last, err := s.store.Visits(ctx, fac, w.Shift(-7))
	if err != nil {
		return nil, err
	}
	on, scheduled, bySpec := onDuty(st.Doctors)
	out := map[string]any{
		"facility_name": f.Name, "visits_today": st.Visits, "visits_vs_last_week_pct": pct(st.Visits, last), "waiting_now": st.WaitingNow,
		"avg_wait_minutes": nil, "doctors_on_duty": map[string]any{"on_duty": on, "scheduled": scheduled},
		"revenue_today_idr": nil, "stock_attention": nil,
	}
	if st.AvgWait != nil {
		out["avg_wait_minutes"] = *st.AvgWait
	}
	hours, peak, best := []map[string]any{}, any(nil), 0
	for _, h := range st.ByHour {
		var hour int
		_, _ = fmt.Sscan(h.Date, &hour)
		hours = append(hours, map[string]any{"hour": hour, "count": h.Count})
		if h.Count > best {
			best, peak = h.Count, hour
		}
	}
	out["visits_by_hour"], out["peak_hour"] = hours, peak
	groups := []map[string]any{}
	for _, g := range st.WaitingBySpecialty {
		groups = append(groups, map[string]any{"service": g.Specialty, "waiting": g.Waiting, "load_pct": LoadPct(g.Waiting, bySpec[g.Specialty])})
	}
	out["waiting_by_service"] = groups
	docs := []map[string]any{}
	for _, d := range st.Doctors {
		booked := 0
		if d.HasHours && !d.OnLeave && d.WorkMinutes > 0 {
			booked = int(math.Min(100, math.Round(100*float64(d.BookedMinutes)/float64(d.WorkMinutes))))
		}
		docs = append(docs, map[string]any{"user_id": d.UserID, "full_name": d.FullName, "specialty": d.Specialty, "state": State(d), "booked_pct": booked})
	}
	out["doctors"] = docs
	if s.revenue != nil {
		total, err := s.revenue.Collected(ctx, fac, w.From, w.To)
		if err != nil {
			slog.Warn("dashboard revenue unavailable", "facility_id", fac, "error", err)
		} else {
			prev, perr := s.revenue.Collected(ctx, fac, w.Shift(-7).From, w.Shift(-7).To)
			var vs any
			if perr == nil && prev > 0 {
				vs = int(math.Round(100 * float64(total-prev) / float64(prev)))
			}
			out["revenue_today_idr"] = map[string]any{"total": total, "cashier": total, "pharmacy": nil, "vs_last_week_pct": vs}
		}
	}
	return out, nil
}

func (s *Service) pharmacy(ctx context.Context, fac string, w domain.Window) (map[string]any, error) {
	st, err := s.store.Pharmacy(ctx, fac, w)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"queue":           map[string]any{"to_verify": st.ToVerify, "preparing": st.Preparing, "ready_for_pickup": st.Ready, "collected_today": st.CollectedToday},
		"sales_today_idr": nil, "stock_attention": nil,
	}, nil
}

func (s *Service) hospital(ctx context.Context, fac string, w domain.Window) (map[string]any, error) {
	cl, err := s.store.Clinic(ctx, fac, w)
	if err != nil {
		return nil, err
	}
	lab, err := s.store.Lab(ctx, fac, w)
	if err != nil {
		return nil, err
	}
	on, _, _ := onDuty(cl.Doctors)
	var wait, labWait any
	if cl.AvgWait != nil {
		wait = *cl.AvgWait
	}
	if lab.AvgWait != nil {
		labWait = *lab.AvgWait
	}
	var flow any
	if s.inpat != nil {
		days, err := s.inpat.Flow(ctx, fac, w.From.AddDate(0, 0, -6), w.To, w.Loc)
		if err != nil {
			return nil, fmt.Errorf("admissions flow: %w", err)
		}
		series := make([]map[string]any, len(days))
		for i, d := range days {
			series[i] = map[string]any{"date": d.Date, "admitted": d.Admitted, "discharged": d.Discharged}
		}
		flow = series
	}
	return map[string]any{
		"admissions_discharges": flow,
		"outpatient":            map[string]any{"patients": cl.Visits, "doctors_on_duty": on, "avg_wait_minutes": wait},
		"departments": []map[string]any{
			{"name": "Outpatient clinics", "patients": cl.Visits, "on_duty": fmt.Sprintf("%d doctors", on), "avg_wait_minutes": wait},
			{"name": "Laboratory", "patients": lab.Patients, "on_duty": nil, "avg_wait_minutes": labWait},
		},
		"wards": nil, "triage": nil, "emergency": nil, "alerts": nil,
	}, nil
}

// IsForbidden is for the handler.
func IsForbidden(err error) bool { return errors.Is(err, domain.ErrForbidden) }
