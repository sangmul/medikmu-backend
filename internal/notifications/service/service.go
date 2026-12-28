// Package service implements the notifications use cases: the producer-facing Notify, the in-app list, preferences,
// devices and the delivery worker.
package service

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // device timezones must resolve on hosts without a tz database

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
	"github.com/sangmul/medikmu-backend/internal/platform/push"
)

// Resolver turns IDs into display names at read time, so names are never stored with a notification. Both lookups
// return false when the name is unknown or not visible to the caller.
type Resolver interface {
	PatientName(ctx context.Context, facilityID, patientID string) (string, bool)
	FamilyMemberName(ctx context.Context, userID, familyMemberID string) (string, bool)
}

// Family checks that a family member belongs to the caller. It returns domain.ErrFamilyMemberNotFound otherwise.
type Family interface {
	CheckMember(ctx context.Context, userID, familyMemberID string) error
}

// Home is the patient app's home summary. Other modules add to it through HomeSource.
type Home struct {
	FamilyMemberID         string
	NextVisit              map[string]any
	Attention              []map[string]any
	NewLabResults          int
	HasUnreadNotifications bool
}

// HomeSource lets another module contribute to the home summary through its own service interface.
type HomeSource interface {
	Contribute(ctx context.Context, userID, familyMemberID string, h *Home) error
}

// Service is the notifications use cases.
type Service struct {
	store    domain.Store
	push     push.Sender
	mail     mailer.Mailer
	resolver Resolver
	family   Family
	sources  []HomeSource
	now      func() time.Time
	backoff  []time.Duration
	jobs     chan domain.Notification
	events   domain.Events
}

// Option customises a Service.
type Option func(*Service)

// WithEvents tells online users about new notifications over the realtime gateway.
func WithEvents(e domain.Events) Option { return func(s *Service) { s.events = e } }

// WithPush sets the push sender (default: no-op).
func WithPush(p push.Sender) Option { return func(s *Service) { s.push = p } }

// WithMailer enables e-mail delivery.
func WithMailer(m mailer.Mailer) Option { return func(s *Service) { s.mail = m } }

// WithResolver enables names in rendered details.
func WithResolver(r Resolver) Option { return func(s *Service) { s.resolver = r } }

// WithFamily enables the family-member ownership check of the home summary.
func WithFamily(f Family) Option { return func(s *Service) { s.family = f } }

// WithHomeSource registers a contributor to the home summary.
func WithHomeSource(h HomeSource) Option {
	return func(s *Service) { s.sources = append(s.sources, h) }
}

// AddHomeSource registers a contributor once the module it reads from exists. Call it while wiring, before serving.
func (s *Service) AddHomeSource(h HomeSource) { s.sources = append(s.sources, h) }

// WithClock replaces the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithBackoff sets the waits between push retries (tests use none).
func WithBackoff(d ...time.Duration) Option { return func(s *Service) { s.backoff = d } }

// New returns a Service.
func New(store domain.Store, opts ...Option) *Service {
	s := &Service{store: store, push: push.Noop{}, now: time.Now,
		backoff: []time.Duration{time.Second, 5 * time.Second}, jobs: make(chan domain.Notification, 256)}
	for _, o := range opts {
		o(s)
	}
	return s
}

var (
	uuidRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	clockRe  = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	deviceRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
)

func invalid(fields map[string]string) error { return &domain.ValidationError{Fields: fields} }

// scope derives whose notifications the caller may touch: the active facility's, or the personal context's.
func scope(who authctx.Principal) (domain.Scope, error) {
	if who.UserID == "" || (who.HasFacility() && who.Role == "") {
		return domain.Scope{}, domain.ErrForbidden
	}
	return domain.Scope{UserID: who.UserID, FacilityID: who.FacilityID}, nil
}

func (s *Service) since() time.Time { return s.now().Add(-domain.Retention) }

// --- producers ---

// Notify records a notification for a user and queues its delivery (push and e-mail, per the user's preferences).
// It is the interface other modules (labs, appointments, messages, security) call. The in-app row is always created.
func (s *Service) Notify(ctx context.Context, e domain.Event) error {
	if err := validateEvent(e); err != nil {
		return err
	}
	n, err := s.store.Upsert(ctx, domain.Notification{UserID: e.UserID, FacilityID: e.FacilityID, Kind: e.Kind, Data: e.Data,
		DedupeKey: e.DedupeKey, FamilyMemberID: e.FamilyMemberID, TargetType: e.TargetType, TargetID: e.TargetID})
	if err != nil {
		return err
	}
	if s.events != nil {
		title := patientTitles[n.Kind]
		if n.FacilityID != "" {
			title = staffTitles[n.Kind]
		}
		s.events.Created(n.UserID, n.ID, n.Kind, title)
	}
	select {
	case s.jobs <- n:
	default:
		slog.Warn("notification delivery queue full; in-app notification kept", "notification_id", n.ID)
	}
	return nil
}

func validateEvent(e domain.Event) error {
	f := map[string]string{}
	if !uuidRe.MatchString(e.UserID) {
		f["user_id"] = "bukan uuid"
	}
	audience := domain.PatientKinds
	if e.FacilityID != "" {
		audience = domain.StaffKinds
		if !uuidRe.MatchString(e.FacilityID) {
			f["facility_id"] = "bukan uuid"
		}
	}
	if !audience[e.Kind] {
		f["kind"] = "jenis tidak dikenal untuk penerima ini"
	}
	if e.FamilyMemberID != "" && !uuidRe.MatchString(e.FamilyMemberID) {
		f["family_member_id"] = "bukan uuid"
	}
	if e.TargetType != "" && !domain.TargetTypes[e.TargetType] {
		f["target_type"] = "jenis target tidak dikenal"
	}
	if len(e.DedupeKey) > 120 || len(e.TargetID) > 64 {
		f["dedupe_key"] = "terlalu panjang"
	}
	for k, v := range e.Data {
		switch v.(type) {
		case string, bool, int, int64, float64:
		default:
			f["data."+k] = "hanya nilai skalar (ID, jumlah, enum)"
		}
	}
	if len(f) > 0 {
		return invalid(f)
	}
	return nil
}

// --- in-app list ---

// Query is the caller's list request.
type Query struct {
	UnreadOnly bool
	Category   string // personal context only
	Limit      int
	Cursor     *domain.Cursor
}

// StaffItem is a rendered facility-context notification.
type StaffItem struct {
	ID, Kind, Title, Detail, LinkPath, ResourceType, ResourceID string
	Read                                                        bool
	CreatedAt                                                   time.Time
}

// PatientItem is a rendered personal-context notification.
type PatientItem struct {
	ID, Category, Title, Body, FamilyMemberID, TargetType, TargetID string
	ReadAt                                                          *time.Time
	CreatedAt                                                       time.Time
}

// Page is one page; exactly one of Staff and Patient is used, by context.
type Page struct {
	Staff       []StaffItem
	Patient     []PatientItem
	NextCursor  *domain.Cursor
	UnreadCount int
}

// List returns the caller's notifications, newest first, rendered for their context.
func (s *Service) List(ctx context.Context, who authctx.Principal, q Query) (Page, error) {
	sc, err := scope(who)
	if err != nil {
		return Page{}, err
	}
	limit := q.Limit
	switch {
	case limit == 0:
		limit = domain.DefaultLimit
	case limit < 0 || limit > domain.MaxLimit:
		return Page{}, invalid(map[string]string{"limit": "1-100"})
	}
	if q.Category != "" && (sc.FacilityID != "" || !domain.PatientKinds[q.Category]) {
		return Page{}, invalid(map[string]string{"category": "kategori tidak dikenal"})
	}
	rows, err := s.store.List(ctx, sc, domain.ListFilter{UnreadOnly: q.UnreadOnly, Kind: q.Category, Since: s.since()}, q.Cursor, limit+1)
	if err != nil {
		return Page{}, err
	}
	var page Page
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.NextCursor = &domain.Cursor{At: last.CreatedAt, ID: last.ID}
	}
	if page.UnreadCount, err = s.store.UnreadCount(ctx, sc, s.since()); err != nil {
		return Page{}, err
	}
	r := newRenderer(ctx, s.resolver, who)
	for _, n := range rows {
		if sc.FacilityID != "" {
			page.Staff = append(page.Staff, r.staff(n))
		} else {
			page.Patient = append(page.Patient, r.patient(n))
		}
	}
	return page, nil
}

// MarkRead marks the caller's notifications read: the given ids, or all of them. Idempotent.
func (s *Service) MarkRead(ctx context.Context, who authctx.Principal, ids []string, all bool) (updated, unread int, err error) {
	sc, err := scope(who)
	if err != nil {
		return 0, 0, err
	}
	switch {
	case all && len(ids) > 0, !all && len(ids) == 0:
		return 0, 0, invalid(map[string]string{"ids": "kirim ids atau all=true, salah satu"})
	case len(ids) > domain.MaxReadIDs:
		return 0, 0, invalid(map[string]string{"ids": "maksimal 100"})
	}
	for _, id := range ids {
		if !uuidRe.MatchString(id) {
			return 0, 0, invalid(map[string]string{"ids": "bukan uuid"})
		}
	}
	if updated, err = s.store.MarkRead(ctx, sc, ids, all, s.since()); err != nil {
		return 0, 0, err
	}
	if unread, err = s.store.UnreadCount(ctx, sc, s.since()); err != nil {
		return 0, 0, err
	}
	return updated, unread, nil
}

// Purge deletes notifications past the retention period and returns how many.
func (s *Service) Purge(ctx context.Context) (int, error) {
	return s.store.Purge(ctx, s.since())
}

// --- preferences ---

// StaffPreferences returns the web toggles (defaults until saved). Facility context.
func (s *Service) StaffPreferences(ctx context.Context, who authctx.Principal) (domain.StaffPrefs, error) {
	if !who.HasFacility() || who.Role == "" {
		return domain.StaffPrefs{}, domain.ErrForbidden
	}
	p, ok, err := s.store.StaffPrefs(ctx, who.UserID)
	if err != nil {
		return domain.StaffPrefs{}, err
	}
	if !ok {
		return domain.DefaultStaffPrefs(), nil
	}
	return p, nil
}

// SaveStaffPreferences replaces the web toggles. Security alerts are always on and not configurable.
func (s *Service) SaveStaffPreferences(ctx context.Context, who authctx.Principal, p domain.StaffPrefs) (domain.StaffPrefs, error) {
	if !who.HasFacility() || who.Role == "" {
		return domain.StaffPrefs{}, domain.ErrForbidden
	}
	if err := s.store.SaveStaffPrefs(ctx, who.UserID, p); err != nil {
		return domain.StaffPrefs{}, err
	}
	return p, nil
}

// PatientPreferences returns the patient app settings (defaults until saved). Personal context.
func (s *Service) PatientPreferences(ctx context.Context, who authctx.Principal) (domain.PatientPrefs, error) {
	if who.UserID == "" || who.HasFacility() {
		return domain.PatientPrefs{}, domain.ErrForbidden
	}
	p, ok, err := s.store.PatientPrefs(ctx, who.UserID)
	if err != nil {
		return domain.PatientPrefs{}, err
	}
	if !ok {
		return domain.DefaultPatientPrefs(), nil
	}
	return p, nil
}

// SavePatientPreferences replaces the patient app settings.
func (s *Service) SavePatientPreferences(ctx context.Context, who authctx.Principal, p domain.PatientPrefs) (domain.PatientPrefs, error) {
	if who.UserID == "" || who.HasFacility() {
		return domain.PatientPrefs{}, domain.ErrForbidden
	}
	if err := validatePatientPrefs(p); err != nil {
		return domain.PatientPrefs{}, err
	}
	if err := s.store.SavePatientPrefs(ctx, who.UserID, p); err != nil {
		return domain.PatientPrefs{}, err
	}
	return p, nil
}

func validatePatientPrefs(p domain.PatientPrefs) error {
	f := map[string]string{}
	known := map[string]bool{}
	for _, c := range domain.PatientCategories {
		known[c] = true
		if _, ok := p.Categories[c]; !ok {
			f["categories."+c] = "wajib diisi"
		}
	}
	for c, v := range p.Categories {
		switch {
		case !known[c]:
			f["categories."+c] = "kategori tidak dikenal"
		case v.LeadMinutes < 0 || v.LeadMinutes > 120:
			f["categories."+c+".lead_minutes"] = "0-120"
		case v.LeadMinutes != 0 && c != domain.KindMedicine:
			f["categories."+c+".lead_minutes"] = "hanya untuk obat"
		}
	}
	if !clockRe.MatchString(p.QuietFrom) {
		f["quiet_hours.from"] = "format HH:MM"
	}
	if !clockRe.MatchString(p.QuietTo) {
		f["quiet_hours.to"] = "format HH:MM"
	}
	if len(f) > 0 {
		return invalid(f)
	}
	if sys, ok := p.Categories[domain.KindSystem]; ok && !sys.Push {
		return &domain.ValidationError{Code: "category_required",
			Fields: map[string]string{"categories.system.push": "notifikasi sistem tidak dapat dimatikan"}}
	}
	return nil
}

// --- devices ---

// DeviceInput is a registration request.
type DeviceInput struct {
	Platform, Token, DeviceID, DeviceName, AppVersion, Locale, Timezone string
}

// RegisterDevice registers or refreshes a push token for the caller. created tells a first registration.
func (s *Service) RegisterDevice(ctx context.Context, who authctx.Principal, in DeviceInput) (dev domain.Device, created bool, err error) {
	if who.UserID == "" {
		return domain.Device{}, false, domain.ErrForbidden
	}
	f := map[string]string{}
	switch in.Platform {
	case "web", "android", "ios":
	default:
		f["platform"] = "pilih web, android, atau ios"
	}
	in.Token = strings.TrimSpace(in.Token)
	if in.Token == "" || len(in.Token) > 4096 || strings.ContainsAny(in.Token, " \t\r\n") {
		f["token"] = "token wajib diisi"
	}
	if in.DeviceID != "" && !deviceRe.MatchString(in.DeviceID) {
		f["device_id"] = "format tidak valid"
	}
	if len(in.DeviceName) > 100 {
		f["device_name"] = "maksimal 100 karakter"
	}
	if len(in.AppVersion) > 40 || len(in.Locale) > 20 {
		f["app_version"] = "terlalu panjang"
	}
	if in.Timezone != "" {
		if _, err := time.LoadLocation(in.Timezone); err != nil || len(in.Timezone) > 64 {
			f["timezone"] = "zona waktu tidak dikenal"
		}
	}
	if len(f) > 0 {
		return domain.Device{}, false, invalid(f)
	}
	return s.store.UpsertDevice(ctx, domain.Device{UserID: who.UserID, DeviceID: in.DeviceID, Platform: in.Platform, Token: in.Token,
		DeviceName: in.DeviceName, AppVersion: in.AppVersion, Locale: in.Locale, Timezone: in.Timezone})
}

// DeleteDevice unregisters one of the caller's devices by registration id or client device id. Unknown ids and other
// people's devices are indistinguishable: nothing happens and there is no error.
func (s *Service) DeleteDevice(ctx context.Context, who authctx.Principal, idOrDeviceID string) error {
	if who.UserID == "" {
		return domain.ErrForbidden
	}
	if !deviceRe.MatchString(idOrDeviceID) {
		return nil
	}
	return s.store.DeleteDevice(ctx, who.UserID, idOrDeviceID)
}

// --- home ---

// Home returns the patient app's home summary for one family member. Personal context.
func (s *Service) Home(ctx context.Context, who authctx.Principal, familyMemberID string) (Home, error) {
	if who.UserID == "" || who.HasFacility() {
		return Home{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(familyMemberID) {
		return Home{}, invalid(map[string]string{"family_member_id": "wajib diisi (uuid)"})
	}
	if s.family != nil {
		if err := s.family.CheckMember(ctx, who.UserID, familyMemberID); err != nil {
			return Home{}, err
		}
	}
	h := Home{FamilyMemberID: familyMemberID, Attention: []map[string]any{}}
	for _, src := range s.sources {
		if err := src.Contribute(ctx, who.UserID, familyMemberID, &h); err != nil {
			return Home{}, fmt.Errorf("home source: %w", err)
		}
	}
	unread, err := s.store.UnreadCount(ctx, domain.Scope{UserID: who.UserID}, s.since())
	if err != nil {
		return Home{}, err
	}
	h.HasUnreadNotifications = unread > 0
	return h, nil
}
