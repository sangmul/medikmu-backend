// Package service implements the settings use cases. Authorization (role + facility) and auditing happen here, never
// only in the HTTP layer.
package service

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/settings/domain"
)

// PurposePhoto is the files purpose of a practitioner photo.
const PurposePhoto = "practitioner_photo"

// Files is the part of the files module the profile photo needs. cmd/api adapts the files service to it.
type Files interface {
	CheckAttachable(ctx context.Context, owner, facilityID, purpose string, ids []string) error
	AttachToFacility(ctx context.Context, owner, facilityID, purpose string, ids []string) error
	DownloadURL(ctx context.Context, who authctx.Principal, fileID string) (string, error)
}

// Directory resolves a user's display name (owned by the auth module).
type Directory interface {
	FullName(ctx context.Context, userID string) (string, error)
}

// Notifier tells a facility's admins that a practitioner changed a licence number.
type Notifier interface {
	LicenceChanged(ctx context.Context, facilityID, practitionerID string) error
}

// Service holds the settings use cases.
type Service struct {
	store    domain.Store
	audit    audit.Recorder
	now      func() time.Time
	files    Files     // nil: photos are not available
	dir      Directory // nil: full_name is empty
	notifier Notifier  // nil: no notification
}

// Option customizes a Service.
type Option func(*Service)

// WithFiles enables profile photos.
func WithFiles(f Files) Option { return func(s *Service) { s.files = f } }

// WithDirectory supplies the practitioner's display name.
func WithDirectory(d Directory) Option { return func(s *Service) { s.dir = d } }

// WithNotifier notifies facility admins about licence changes.
func WithNotifier(n Notifier) Option { return func(s *Service) { s.notifier = n } }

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

var (
	practitionerRoles = map[string]bool{domain.RoleAdmin: true, domain.RoleDoctor: true, domain.RoleNurse: true, domain.RolePharmacist: true}
	callRoles         = map[string]bool{domain.RoleAdmin: true, domain.RoleDoctor: true, domain.RoleNurse: true, domain.RoleStaff: true}
)

func isStaff(who authctx.Principal) bool { return who.UserID != "" && who.HasFacility() }

func allowed(who authctx.Principal, roles map[string]bool) bool {
	return isStaff(who) && roles[who.Role]
}

func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource, id string, meta map[string]any) error {
	if s.audit == nil {
		return nil
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// --- practitioner profile ---

// PractitionerView is the profile of the caller in the active facility.
type PractitionerView struct {
	UserID, FacilityID, FullName string
	domain.Practitioner
	PhotoURL string // empty: no photo
}

// Practitioner returns the caller's professional profile. Doctor, nurse, pharmacist and admin.
func (s *Service) Practitioner(ctx context.Context, who authctx.Principal) (PractitionerView, error) {
	if !allowed(who, practitionerRoles) {
		return PractitionerView{}, domain.ErrForbidden
	}
	p, err := s.store.Practitioner(ctx, who.UserID)
	if err != nil {
		return PractitionerView{}, err
	}
	return s.view(ctx, who, p), nil
}

// PractitionerOf returns the professional profile and name of any user, for the printed documents of other modules (the
// doctor's STR and SIP on a prescription). Like the other module ports it checks no role and writes no audit row: the
// calling module authorizes and audits its own document.
func (s *Service) PractitionerOf(ctx context.Context, userID string) (domain.Practitioner, string, error) {
	p, err := s.store.Practitioner(ctx, userID)
	if err != nil {
		return domain.Practitioner{}, "", err
	}
	name := ""
	if s.dir != nil {
		if n, err := s.dir.FullName(ctx, userID); err == nil {
			name = n
		}
	}
	return p, name, nil
}

func (s *Service) view(ctx context.Context, who authctx.Principal, p domain.Practitioner) PractitionerView {
	v := PractitionerView{UserID: who.UserID, FacilityID: who.FacilityID, Practitioner: p}
	if s.dir != nil {
		if name, err := s.dir.FullName(ctx, who.UserID); err == nil {
			v.FullName = name
		} else {
			slog.Error("practitioner name lookup failed", "error", err)
		}
	}
	if p.PhotoFileID != "" && s.files != nil {
		if url, err := s.files.DownloadURL(ctx, who, p.PhotoFileID); err == nil {
			v.PhotoURL = url
		} else {
			slog.Error("practitioner photo url failed", "file_id", p.PhotoFileID, "error", err)
		}
	}
	return v
}

var (
	digitsOnly  = regexp.MustCompile(`^[0-9]+$`)
	isoDate     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	uuidRe      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	maxYearsOut = 15
)

func runes(s string) int { return utf8.RuneCountInString(s) }

func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// cleanText trims and validates a free-text field.
func cleanText(fields map[string]string, name, v string, max int) string {
	v = strings.TrimSpace(v)
	if runes(v) > max {
		fields[name] = fmt.Sprintf("maksimal %d karakter", max)
	} else if hasControl(strings.ReplaceAll(v, "\n", "")) {
		fields[name] = "mengandung karakter yang tidak diizinkan"
	}
	return v
}

// validateProfile normalizes and checks a profile update.
func (s *Service) validateProfile(in domain.ProfileUpdate) (domain.ProfileUpdate, error) {
	fields := map[string]string{}
	out := in
	out.Specialty = cleanText(fields, "specialty", in.Specialty, 80)
	if out.Specialty == "" && fields["specialty"] == "" {
		fields["specialty"] = "wajib diisi"
	}
	out.Title = cleanText(fields, "title", in.Title, 80)
	out.Bio = cleanText(fields, "bio", in.Bio, 500)
	if in.Photo.Set && in.Photo.Value != "" && !uuidRe.MatchString(in.Photo.Value) {
		fields["photo_file_id"] = "bukan uuid"
	}

	p := &out.Credentials
	number := func(name string, o *domain.Opt, check func(string) string) {
		if !o.Set {
			return
		}
		o.Value = strings.TrimSpace(o.Value)
		if o.Value == "" {
			return
		}
		if msg := check(o.Value); msg != "" {
			fields["credentials."+name] = msg
		}
	}
	free := func(v string) string {
		if runes(v) > 40 || hasControl(v) {
			return "maksimal 40 karakter"
		}
		return ""
	}
	number("str_number", &p.STRNumber, func(v string) string {
		if len(v) != 16 || !digitsOnly.MatchString(v) {
			return "harus 16 digit angka"
		}
		return ""
	})
	number("stra_number", &p.STRANumber, func(v string) string {
		if len(v) < 10 || len(v) > 30 || !digitsOnly.MatchString(v) {
			return "minimal 10 digit angka"
		}
		return ""
	})
	number("sip_number", &p.SIPNumber, free)
	number("sipa_number", &p.SIPANumber, free)

	limit := s.now().AddDate(maxYearsOut, 0, 0)
	date := func(name string, o *domain.Opt) {
		number(name, o, func(v string) string {
			t, err := time.Parse("2006-01-02", v)
			if err != nil || !isoDate.MatchString(v) {
				return "format YYYY-MM-DD"
			}
			if t.After(limit) {
				return fmt.Sprintf("paling lama %d tahun ke depan", maxYearsOut)
			}
			return ""
		})
	}
	date("str_expiry", &p.STRExpiry)
	date("sip_expiry", &p.SIPExpiry)
	date("stra_expiry", &p.STRAExpiry)
	date("sipa_expiry", &p.SIPAExpiry)

	if len(fields) > 0 {
		return in, &domain.ValidationError{Fields: fields}
	}
	return out, nil
}

// UpdatePractitioner saves the caller's professional profile. A changed licence number clears the verification and
// notifies the facility admins.
func (s *Service) UpdatePractitioner(ctx context.Context, who authctx.Principal, in domain.ProfileUpdate) (PractitionerView, error) {
	if !allowed(who, practitionerRoles) {
		return PractitionerView{}, domain.ErrForbidden
	}
	in, err := s.validateProfile(in)
	if err != nil {
		return PractitionerView{}, err
	}
	photoChanged := in.Photo.Set
	if in.Photo.Set && in.Photo.Value != "" {
		if s.files == nil {
			return PractitionerView{}, domain.ErrFileNotFound
		}
		ids := []string{in.Photo.Value}
		if err := s.files.CheckAttachable(ctx, who.UserID, who.FacilityID, PurposePhoto, ids); err != nil {
			return PractitionerView{}, err
		}
		if err := s.files.AttachToFacility(ctx, who.UserID, who.FacilityID, PurposePhoto, ids); err != nil {
			return PractitionerView{}, err
		}
	}
	p, licenceChanged, err := s.store.SavePractitioner(ctx, who.UserID, in)
	if err != nil {
		return PractitionerView{}, err
	}
	if err := s.record(ctx, who, "practitioner.update", "practitioner", who.UserID,
		map[string]any{"licence_changed": licenceChanged, "photo_changed": photoChanged}); err != nil {
		return PractitionerView{}, err
	}
	if licenceChanged && s.notifier != nil {
		if err := s.notifier.LicenceChanged(ctx, who.FacilityID, who.UserID); err != nil {
			slog.Error("licence change notification failed", "error", err)
		}
	}
	return s.view(ctx, who, p), nil
}

// --- call settings ---

var placeholderRe = regexp.MustCompile(`\{([^{}]*)\}`)

var knownPlaceholders = map[string]bool{"nama": true, "dokter": true, "ruang": true}

// CallSettings returns the caller's call settings in the active facility (defaults until saved).
func (s *Service) CallSettings(ctx context.Context, who authctx.Principal) (domain.CallSettings, error) {
	if !allowed(who, callRoles) {
		return domain.CallSettings{}, domain.ErrForbidden
	}
	cs, found, err := s.store.CallSettings(ctx, who.UserID, who.FacilityID)
	if err != nil {
		return domain.CallSettings{}, err
	}
	if !found {
		return domain.DefaultCallSettings(), nil
	}
	return cs, nil
}

// SaveCallSettings replaces the caller's call settings.
func (s *Service) SaveCallSettings(ctx context.Context, who authctx.Principal, in domain.CallSettings) (domain.CallSettings, error) {
	if !allowed(who, callRoles) {
		return domain.CallSettings{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	in.Speech = cleanText(fields, "speech", in.Speech, 300)
	if in.Speech == "" && fields["speech"] == "" {
		fields["speech"] = "wajib diisi"
	}
	in.Screen = cleanText(fields, "screen", in.Screen, 300)
	in.Room = cleanText(fields, "room", in.Room, 100)
	in.Voice = cleanText(fields, "voice", in.Voice, 100)
	if in.Repeat < 1 || in.Repeat > 5 {
		fields["repeat"] = "bilangan bulat 1-5"
	}
	if !(in.Rate >= 0.5 && in.Rate <= 1.5) {
		fields["rate"] = "antara 0,5 dan 1,5"
	}
	if len(fields) > 0 {
		return domain.CallSettings{}, &domain.ValidationError{Fields: fields}
	}
	for _, name := range []string{"speech", "screen"} {
		text := in.Speech
		if name == "screen" {
			text = in.Screen
		}
		for _, m := range placeholderRe.FindAllStringSubmatch(text, -1) {
			if !knownPlaceholders[m[1]] {
				return domain.CallSettings{}, &domain.ValidationError{Code: "unknown_placeholder",
					Fields: map[string]string{name: "gunakan hanya {nama}, {dokter}, dan {ruang}"}}
			}
		}
		if strings.ContainsAny(strings.ReplaceAll(placeholderRe.ReplaceAllString(text, ""), "\n", ""), "{}") {
			return domain.CallSettings{}, &domain.ValidationError{Code: "unknown_placeholder",
				Fields: map[string]string{name: "kurung kurawal tidak berpasangan"}}
		}
	}
	if err := s.store.SaveCallSettings(ctx, who.UserID, who.FacilityID, in); err != nil {
		return domain.CallSettings{}, err
	}
	return in, nil
}

// ResetCallSettings deletes the saved settings and returns the defaults.
func (s *Service) ResetCallSettings(ctx context.Context, who authctx.Principal) (domain.CallSettings, error) {
	if !allowed(who, callRoles) {
		return domain.CallSettings{}, domain.ErrForbidden
	}
	if err := s.store.DeleteCallSettings(ctx, who.UserID, who.FacilityID); err != nil {
		return domain.CallSettings{}, err
	}
	return domain.DefaultCallSettings(), nil
}

// --- connected apps ---

// Integration is a catalogue entry with the caller's connection state.
type Integration struct {
	App
	Connected   bool
	ConnectedAt *time.Time
}

func index(list []domain.Connection) map[string]domain.Connection {
	m := make(map[string]domain.Connection, len(list))
	for _, c := range list {
		m[c.Key] = c
	}
	return m
}

func merge(a App, c domain.Connection) Integration {
	return Integration{App: a, Connected: c.Connected, ConnectedAt: c.ConnectedAt}
}

// Integrations lists the catalogue. Any staff role.
func (s *Service) Integrations(ctx context.Context, who authctx.Principal) ([]Integration, error) {
	if !isStaff(who) {
		return nil, domain.ErrForbidden
	}
	fac, usr, err := s.store.Connections(ctx, who.FacilityID, who.UserID)
	if err != nil {
		return nil, err
	}
	fi, ui := index(fac), index(usr)
	out := make([]Integration, 0, len(Catalogue))
	for _, a := range Catalogue {
		if a.Scope == ScopeUser {
			out = append(out, merge(a, ui[a.Key]))
		} else {
			out = append(out, merge(a, fi[a.Key]))
		}
	}
	return out, nil
}

// SetIntegration connects or disconnects an app. Facility-scope apps need an admin; a user-scope app belongs to the
// caller. Connecting an app that is not launched yet is refused; disconnecting is always allowed.
func (s *Service) SetIntegration(ctx context.Context, who authctx.Principal, key string, connected bool) (Integration, error) {
	if !isStaff(who) {
		return Integration{}, domain.ErrForbidden
	}
	app, ok := appByKey(key)
	if !ok {
		return Integration{}, domain.ErrIntegrationNotFound
	}
	owner := ""
	if app.Scope == ScopeUser {
		owner = who.UserID
	} else if who.Role != domain.RoleAdmin {
		return Integration{}, domain.ErrForbidden
	}
	if connected && !app.Launched {
		return Integration{}, domain.ErrIntegrationClosed
	}
	c, err := s.store.SetConnection(ctx, who.FacilityID, owner, key, connected, who.UserID, s.now())
	if err != nil {
		return Integration{}, err
	}
	action := "integration.disconnect"
	if connected {
		action = "integration.connect"
	}
	if err := s.record(ctx, who, action, "integration", "", map[string]any{"key": key, "scope": app.Scope}); err != nil {
		return Integration{}, err
	}
	return merge(app, c), nil
}

// SetCredentials replaces the given licence fields of a user for trusted in-process callers (the compliance module's permit
// editor, which applies its own role check and writes its own audit row). The rest of the profile is left as it is; a changed
// licence number clears the verification.
func (s *Service) SetCredentials(ctx context.Context, userID string, patch domain.CredentialsPatch) error {
	cur, err := s.store.Practitioner(ctx, userID)
	if err != nil {
		return err
	}
	_, _, err = s.store.SavePractitioner(ctx, userID, domain.ProfileUpdate{Specialty: cur.Specialty, Title: cur.Title, Bio: cur.Bio, Credentials: patch})
	return err
}
