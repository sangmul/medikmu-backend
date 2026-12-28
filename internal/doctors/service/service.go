// Package service implements the doctors use cases. Authorization (role + facility) and auditing happen here,
// never only in the HTTP layer.
package service

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/doctors/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	defaultLimit = 50
	maxLimit     = 100
	// maxQueryRunes caps the search text: it feeds ILIKE '%...%' patterns.
	maxQueryRunes = 100
)

var (
	phoneRe = regexp.MustCompile(`^\+?[0-9 ()\-]+$`)
	digitRe = regexp.MustCompile(`[^0-9]`)
)

// HoursChecker is the consumer-side port for the rule "a doctor can only be bookable when at least one weekly
// hours row exists". The schedules module (issue #12) implements it and is wired in cmd/api/main.go with WithHours.
type HoursChecker interface {
	HasHours(ctx context.Context, facilityID, userID string) (bool, error)
}

// Service holds the doctors use cases.
type Service struct {
	store domain.Store
	audit audit.Recorder
	hours HoursChecker // nil: the hours rule is not enforced
	now   func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithHours enforces the hours rule on bookable=true. Until schedules (issue #12) wire it, the rule is not checked.
func WithHours(h HoursChecker) Option { return func(s *Service) { s.hours = h } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ListInput is the directory query.
type ListInput struct {
	Query     string
	Specialty string
	Bookable  *bool
	Cursor    *domain.Cursor
	Limit     int
}

// List returns a page of the active facility's doctors ordered by name.
func (s *Service) List(ctx context.Context, who authctx.Principal, in ListInput) (domain.Page, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return domain.Page{}, domain.ErrForbidden
	}
	if in.Specialty != "" && !domain.ValidSpecialty(in.Specialty) {
		return domain.Page{}, &domain.ValidationError{Fields: map[string]string{"specialty": "spesialisasi tidak dikenal"}}
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	limit = min(limit, maxLimit)

	rows, err := s.store.List(ctx, who.FacilityID, domain.ListFilter{
		Query: clip(in.Query, maxQueryRunes), Specialty: in.Specialty, Bookable: in.Bookable, Cursor: in.Cursor, Limit: limit,
	})
	if err != nil {
		return domain.Page{}, err
	}
	page := domain.Page{Doctors: rows}
	if len(rows) > limit {
		page.Doctors = rows[:limit]
		last := rows[limit-1]
		page.Next = &domain.Cursor{Name: strings.ToLower(last.FullName), ID: last.UserID}
	}
	return page, nil
}

// Get returns one doctor's full profile (licences included).
func (s *Service) Get(ctx context.Context, who authctx.Principal, userID string) (domain.Doctor, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return domain.Doctor{}, domain.ErrForbidden
	}
	return s.store.Get(ctx, who.FacilityID, userID)
}

// Update replaces a doctor's profile. Admin, or the doctor themself.
func (s *Service) Update(ctx context.Context, who authctx.Principal, userID string, in domain.Profile) (domain.Doctor, error) {
	if !who.HasFacility() || !domain.CanEdit(who.Role, who.UserID, userID) {
		return domain.Doctor{}, domain.ErrForbidden
	}
	// Existence first (a user of another facility is a 404, not a validation error).
	cur, err := s.store.Get(ctx, who.FacilityID, userID)
	if err != nil {
		return domain.Doctor{}, err
	}
	// The effective numbers include those the doctor registered at invite acceptance or in /me/practitioner; a request
	// that leaves them blank does not lose them, so bookable validation sees them.
	if strings.TrimSpace(in.STRNumber) == "" {
		in.STRNumber, in.STRExpiry = cur.STRNumber, cmpDefault(in.STRExpiry, cur.STRExpiry)
	}
	if strings.TrimSpace(in.SIPNumber) == "" {
		in.SIPNumber, in.SIPExpiry = cur.SIPNumber, cmpDefault(in.SIPExpiry, cur.SIPExpiry)
	}
	p, fields := validate(in)
	if p.Bookable && s.hours != nil {
		ok, err := s.hours.HasHours(ctx, who.FacilityID, userID)
		if err != nil {
			return domain.Doctor{}, fmt.Errorf("check hours: %w", err)
		}
		if !ok {
			fields["bookable"] = "atur jadwal praktik terlebih dahulu agar dapat dipesan"
		}
	}
	if len(fields) > 0 {
		return domain.Doctor{}, &domain.ValidationError{Fields: fields}
	}
	d, err := s.store.Save(ctx, who.FacilityID, userID, p, s.now())
	if err != nil {
		return domain.Doctor{}, err
	}
	// IDs only: licence numbers and bio are never written to the audit log.
	if err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID,
		Action: "doctor.profile.update", Resource: "doctor_profile", ResourceID: userID,
	}); err != nil {
		return domain.Doctor{}, fmt.Errorf("audit doctor.profile.update: %w", err)
	}
	return d, nil
}

// validate trims and checks a profile; it returns the cleaned profile and field errors (empty when valid).
func validate(in domain.Profile) (domain.Profile, map[string]string) {
	f := map[string]string{}
	p := in
	p.Phone, p.Title, p.Bio = strings.TrimSpace(in.Phone), strings.TrimSpace(in.Title), strings.TrimSpace(in.Bio)
	p.STRNumber, p.SIPNumber = strings.TrimSpace(in.STRNumber), strings.TrimSpace(in.SIPNumber)
	p.STRExpiry, p.SIPExpiry = strings.TrimSpace(in.STRExpiry), strings.TrimSpace(in.SIPExpiry)

	if !domain.ValidSpecialty(p.Specialty) {
		f["specialty"] = "spesialisasi tidak dikenal"
	}
	if p.Phone != "" {
		if n := len(digitRe.ReplaceAllString(p.Phone, "")); !phoneRe.MatchString(p.Phone) || n < 6 || n > 15 || len(p.Phone) > 30 {
			f["phone"] = "nomor telepon tidak valid"
		}
	}
	if utf8.RuneCountInString(p.Title) > 100 {
		f["title"] = "maksimal 100 karakter"
	}
	if utf8.RuneCountInString(p.Bio) > 1000 {
		f["bio"] = "maksimal 1000 karakter"
	}
	if len(p.STRNumber) > 40 {
		f["str_number"] = "maksimal 40 karakter"
	}
	if len(p.SIPNumber) > 60 {
		f["sip_number"] = "maksimal 60 karakter"
	}
	strExp, strOK := parseDate(p.STRExpiry, "str_expiry", f)
	sipExp, sipOK := parseDate(p.SIPExpiry, "sip_expiry", f)
	if strOK && sipOK && !strExp.IsZero() && !sipExp.IsZero() && sipExp.Year() < strExp.Year() {
		f["sip_expiry"] = "tahun tidak boleh lebih awal dari tahun kedaluwarsa STR"
	}
	valid := false
	for _, m := range domain.ValidSlotMinutes {
		valid = valid || p.SlotMinutes == m
	}
	if !valid {
		f["slot_minutes"] = "harus salah satu dari 10, 15, 20, 30, 45, 60"
	}
	if p.FeeInPersonIDR < 0 || p.FeeInPersonIDR > domain.MaxFeeIDR {
		f["fee_in_person_idr"] = "harus antara 0 dan 100000000"
	}
	if p.FeeVideoIDR < 0 || p.FeeVideoIDR > domain.MaxFeeIDR {
		f["fee_video_idr"] = "harus antara 0 dan 100000000"
	}
	if p.Bookable {
		if p.STRNumber == "" {
			f["str_number"] = "wajib diisi agar dapat dipesan"
		}
		if p.SIPNumber == "" {
			f["sip_number"] = "wajib diisi agar dapat dipesan"
		}
	}
	return p, f
}

// parseDate parses an optional YYYY-MM-DD; the zero time means empty. ok is false after recording an error.
func parseDate(v, field string, f map[string]string) (time.Time, bool) {
	if v == "" {
		return time.Time{}, true
	}
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		f[field] = "format tanggal harus YYYY-MM-DD"
		return time.Time{}, false
	}
	return t, true
}

func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

func cmpDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
