package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/settings/domain"
	"github.com/sangmul/medikmu-backend/internal/settings/service"
	"github.com/sangmul/medikmu-backend/internal/settings/settingstest"
)

const (
	facA  = "b0000000-0000-4000-8000-00000000000a"
	facB  = "b0000000-0000-4000-8000-00000000000b"
	photo = "f0000000-0000-4000-8000-000000000001"
)

var fixedNow = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

type fakeFiles struct{ known map[string]bool }

func (f fakeFiles) check(ids []string) error {
	for _, id := range ids {
		if !f.known[id] {
			return domain.ErrFileNotFound
		}
	}
	return nil
}
func (f fakeFiles) CheckAttachable(_ context.Context, _, _, _ string, ids []string) error {
	return f.check(ids)
}
func (f fakeFiles) AttachToFacility(_ context.Context, _, _, _ string, ids []string) error {
	return f.check(ids)
}
func (f fakeFiles) DownloadURL(_ context.Context, _ authctx.Principal, id string) (string, error) {
	return "https://files.test/" + id, nil
}

type fakeDir struct{}

func (fakeDir) FullName(_ context.Context, id string) (string, error) { return "dr. " + id[:1], nil }

type fakeNotifier struct{ calls [][2]string }

func (n *fakeNotifier) LicenceChanged(_ context.Context, facilityID, userID string) error {
	n.calls = append(n.calls, [2]string{facilityID, userID})
	return nil
}

type env struct {
	svc   *service.Service
	store *settingstest.MemStore
	audit *audit.Memory
	notes *fakeNotifier
}

func newEnv() *env {
	st, au, n := settingstest.NewMemStore(), &audit.Memory{}, &fakeNotifier{}
	svc := service.New(st, au, service.WithClock(func() time.Time { return fixedNow }),
		service.WithFiles(fakeFiles{known: map[string]bool{photo: true}}), service.WithDirectory(fakeDir{}), service.WithNotifier(n))
	return &env{svc: svc, store: st, audit: au, notes: n}
}

func who(user, facility, role string) authctx.Principal {
	return authctx.Principal{UserID: user, FacilityID: facility, Role: role}
}

var (
	doctor  = who("a0000000-0000-4000-8000-000000000001", facA, domain.RoleDoctor)
	doctor2 = who("a0000000-0000-4000-8000-000000000002", facA, domain.RoleDoctor)
	admin   = who("a0000000-0000-4000-8000-000000000003", facA, domain.RoleAdmin)
	finance = who("a0000000-0000-4000-8000-000000000004", facA, "finance")
	staff   = who("a0000000-0000-4000-8000-000000000005", facA, domain.RoleStaff)
	patient = authctx.Principal{UserID: "a0000000-0000-4000-8000-000000000006"}
)

func set(v string) domain.Opt { return domain.Opt{Set: true, Value: v} }

func fieldErr(t *testing.T, err error, field, code string) {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || ve.Fields[field] == "" || ve.Code != code {
		t.Fatalf("want %q error on %q, got %v", code, field, err)
	}
}

func goodProfile() domain.ProfileUpdate {
	return domain.ProfileUpdate{Specialty: "Pediatrics", Title: "Pediatrician", Bio: "Nine years in child growth.",
		Credentials: domain.CredentialsPatch{STRNumber: set("1234567890123456"), STRExpiry: set("2029-08-31"), SIPNumber: set("503/1234/SIP-D/2025"), SIPExpiry: set("2028-03-14")}}
}

func TestPractitioner_RolesAndRoundTrip(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	for _, p := range []authctx.Principal{finance, staff, patient} {
		if _, err := e.svc.Practitioner(ctx, p); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s read: %v", p.Role, err)
		}
		if _, err := e.svc.UpdatePractitioner(ctx, p, goodProfile()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s write: %v", p.Role, err)
		}
	}
	empty, err := e.svc.Practitioner(ctx, doctor)
	if err != nil || empty.FullName != "dr. a" || empty.Specialty != "" || empty.PhotoURL != "" || empty.FacilityID != facA {
		t.Fatalf("empty profile: %v %+v", err, empty)
	}
	for _, p := range []authctx.Principal{doctor, admin, who("a0000000-0000-4000-8000-000000000007", facA, domain.RoleNurse), who("a0000000-0000-4000-8000-000000000008", facA, domain.RolePharmacist)} {
		if _, err := e.svc.UpdatePractitioner(ctx, p, goodProfile()); err != nil {
			t.Errorf("%s write: %v", p.Role, err)
		}
	}
	in := goodProfile()
	in.Photo = set(photo)
	got, err := e.svc.UpdatePractitioner(ctx, doctor, in)
	if err != nil || got.Specialty != "Pediatrics" || got.PhotoFileID != photo || got.PhotoURL != "https://files.test/"+photo ||
		got.Credentials.STRNumber != "1234567890123456" || got.Credentials.SIPExpiry != "2028-03-14" {
		t.Fatalf("update: %v %+v", err, got)
	}
}

func TestPractitioner_PhotoRules(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	in := goodProfile()
	in.Photo = set("f0000000-0000-4000-8000-0000000000ff")
	if _, err := e.svc.UpdatePractitioner(ctx, doctor, in); !errors.Is(err, domain.ErrFileNotFound) {
		t.Fatalf("unknown photo: %v", err)
	}
	in.Photo = set("not-a-uuid")
	fieldErr(t, errOf(e.svc.UpdatePractitioner(ctx, doctor, in)), "photo_file_id", "")

	in.Photo = set(photo)
	_, _ = e.svc.UpdatePractitioner(ctx, doctor, in)
	// Omitted keeps the photo, an explicit empty value removes it.
	in.Photo = domain.Opt{}
	if got, _ := e.svc.UpdatePractitioner(ctx, doctor, in); got.PhotoFileID != photo {
		t.Fatalf("photo dropped when omitted: %+v", got)
	}
	in.Photo = set("")
	if got, _ := e.svc.UpdatePractitioner(ctx, doctor, in); got.PhotoFileID != "" || got.PhotoURL != "" {
		t.Fatalf("photo not removed: %+v", got)
	}
}

func errOf[T any](_ T, err error) error { return err }

func TestPractitioner_Validation(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	tests := []struct {
		name  string
		mod   func(*domain.ProfileUpdate)
		field string
	}{
		{"specialty required", func(u *domain.ProfileUpdate) { u.Specialty = "  " }, "specialty"},
		{"specialty too long", func(u *domain.ProfileUpdate) { u.Specialty = strings.Repeat("x", 81) }, "specialty"},
		{"title too long", func(u *domain.ProfileUpdate) { u.Title = strings.Repeat("x", 81) }, "title"},
		{"bio too long", func(u *domain.ProfileUpdate) { u.Bio = strings.Repeat("é", 501) }, "bio"},
		{"str too short", func(u *domain.ProfileUpdate) { u.Credentials.STRNumber = set("12345") }, "credentials.str_number"},
		{"str not digits", func(u *domain.ProfileUpdate) { u.Credentials.STRNumber = set("12345678901234ab") }, "credentials.str_number"},
		{"str too long", func(u *domain.ProfileUpdate) { u.Credentials.STRNumber = set("12345678901234567") }, "credentials.str_number"},
		{"stra too short", func(u *domain.ProfileUpdate) { u.Credentials.STRANumber = set("123456789") }, "credentials.stra_number"},
		{"sip too long", func(u *domain.ProfileUpdate) { u.Credentials.SIPNumber = set(strings.Repeat("1", 41)) }, "credentials.sip_number"},
		{"expiry format", func(u *domain.ProfileUpdate) { u.Credentials.STRExpiry = set("31-08-2029") }, "credentials.str_expiry"},
		{"expiry not a date", func(u *domain.ProfileUpdate) { u.Credentials.SIPExpiry = set("2029-02-30") }, "credentials.sip_expiry"},
		{"expiry too far", func(u *domain.ProfileUpdate) { u.Credentials.STRAExpiry = set("2041-12-06") }, "credentials.stra_expiry"},
		{"sipa expiry too far", func(u *domain.ProfileUpdate) { u.Credentials.SIPAExpiry = set("2099-01-01") }, "credentials.sipa_expiry"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := goodProfile()
			tt.mod(&in)
			fieldErr(t, errOf(e.svc.UpdatePractitioner(ctx, doctor, in)), tt.field, "")
		})
	}
	// Boundaries that are fine: 500 characters, an expiry exactly 15 years out, an expired licence, a 10-digit STRA.
	ok := goodProfile()
	ok.Bio = strings.Repeat("é", 500)
	ok.Credentials.STRAExpiry = set("2041-12-05")
	ok.Credentials.SIPAExpiry = set("2020-01-01")
	ok.Credentials.STRANumber = set("1234567890")
	if _, err := e.svc.UpdatePractitioner(ctx, doctor, ok); err != nil {
		t.Fatalf("valid boundaries rejected: %v", err)
	}
}

func TestPractitioner_CredentialsArePartial(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	if _, err := e.svc.UpdatePractitioner(ctx, doctor, goodProfile()); err != nil {
		t.Fatal(err)
	}
	// Omitted keys stay, an explicit empty value clears.
	in := domain.ProfileUpdate{Specialty: "Pediatrics", Credentials: domain.CredentialsPatch{SIPNumber: set(""), STRANumber: set("9876543210")}}
	got, err := e.svc.UpdatePractitioner(ctx, doctor, in)
	c := got.Credentials
	if err != nil || c.STRNumber != "1234567890123456" || c.STRExpiry != "2029-08-31" || c.SIPNumber != "" || c.STRANumber != "9876543210" {
		t.Fatalf("partial update: %v %+v", err, c)
	}
}

func TestPractitioner_LicenceChangeResetsVerificationAndNotifies(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	_, _ = e.svc.UpdatePractitioner(ctx, doctor, goodProfile())
	e.notes.calls = nil
	e.store.Verify(doctor.UserID, fixedNow)
	if v, _ := e.svc.Practitioner(ctx, doctor); v.LicenceVerifiedAt == nil {
		t.Fatal("setup: not verified")
	}

	// Same numbers, new bio and a new expiry: stays verified, nobody is notified.
	in := goodProfile()
	in.Bio = "Updated bio"
	in.Credentials.STRExpiry = set("2030-01-01")
	got, err := e.svc.UpdatePractitioner(ctx, doctor, in)
	if err != nil || got.LicenceVerifiedAt == nil || len(e.notes.calls) != 0 {
		t.Fatalf("unchanged numbers: %v verified=%v notes=%v", err, got.LicenceVerifiedAt != nil, e.notes.calls)
	}
	// A changed number clears it and notifies once.
	in.Credentials.SIPNumber = set("503/9999/SIP-D/2026")
	got, err = e.svc.UpdatePractitioner(ctx, doctor, in)
	if err != nil || got.LicenceVerifiedAt != nil {
		t.Fatalf("changed number: %v %+v", err, got)
	}
	if len(e.notes.calls) != 1 || e.notes.calls[0] != [2]string{facA, doctor.UserID} {
		t.Fatalf("notifications: %v", e.notes.calls)
	}
}

func TestPractitioner_AuditCarriesIDsOnly(t *testing.T) {
	e := newEnv()
	in := goodProfile()
	in.Bio = "private bio text"
	_, _ = e.svc.UpdatePractitioner(context.Background(), doctor, in)
	if got := e.audit.Actions(); fmt.Sprint(got) != "[practitioner.update]" {
		t.Fatalf("audit: %v", got)
	}
	for _, en := range e.audit.Entries {
		if s := fmt.Sprintf("%+v", en); strings.Contains(s, "1234567890123456") || strings.Contains(s, "private bio") || strings.Contains(s, "SIP-D") {
			t.Fatalf("audit leaks profile content: %s", s)
		}
	}
	e.audit.Err = errors.New("db down")
	if _, err := e.svc.UpdatePractitioner(context.Background(), doctor, goodProfile()); err == nil {
		t.Fatal("update succeeded without an audit row")
	}
}

func TestCallSettings(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	for _, p := range []authctx.Principal{finance, who(doctor.UserID, facA, domain.RolePharmacist), patient} {
		if _, err := e.svc.CallSettings(ctx, p); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", p.Role, err)
		}
	}
	def, err := e.svc.CallSettings(ctx, doctor)
	if err != nil || def != domain.DefaultCallSettings() || def.Repeat != 2 {
		t.Fatalf("defaults: %v %+v", err, def)
	}
	want := domain.CallSettings{Speech: "Pasien {nama}, ke {ruang}, {dokter}.", Screen: "{nama} ke {ruang}", Room: "Ruang 2, Poli Anak", Repeat: 3, Rate: 1.1, Voice: "id-ID"}
	for _, p := range []authctx.Principal{doctor, admin, staff, who("a0000000-0000-4000-8000-000000000009", facA, domain.RoleNurse)} {
		if _, err := e.svc.SaveCallSettings(ctx, p, want); err != nil {
			t.Errorf("%s save: %v", p.Role, err)
		}
	}
	if got, _ := e.svc.CallSettings(ctx, doctor); got != want {
		t.Fatalf("saved: %+v", got)
	}
	// Per user and per facility.
	if got, _ := e.svc.CallSettings(ctx, doctor2); got != domain.DefaultCallSettings() {
		t.Fatalf("another user sees %+v", got)
	}
	if got, _ := e.svc.CallSettings(ctx, who(doctor.UserID, facB, domain.RoleDoctor)); got != domain.DefaultCallSettings() {
		t.Fatalf("another facility sees %+v", got)
	}
	got, err := e.svc.ResetCallSettings(ctx, doctor)
	if err != nil || got != domain.DefaultCallSettings() {
		t.Fatalf("reset: %v %+v", err, got)
	}
	if got, _ := e.svc.CallSettings(ctx, doctor); got != domain.DefaultCallSettings() {
		t.Fatalf("after reset: %+v", got)
	}
}

func TestCallSettings_Validation(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	base := domain.CallSettings{Speech: "Pasien {nama}", Repeat: 2, Rate: 1}
	tests := []struct {
		name  string
		mod   func(*domain.CallSettings)
		field string
		code  string
	}{
		{"speech required", func(c *domain.CallSettings) { c.Speech = " " }, "speech", ""},
		{"speech too long", func(c *domain.CallSettings) { c.Speech = strings.Repeat("a", 301) }, "speech", ""},
		{"screen too long", func(c *domain.CallSettings) { c.Screen = strings.Repeat("a", 301) }, "screen", ""},
		{"room too long", func(c *domain.CallSettings) { c.Room = strings.Repeat("a", 101) }, "room", ""},
		{"voice too long", func(c *domain.CallSettings) { c.Voice = strings.Repeat("a", 101) }, "voice", ""},
		{"repeat 0", func(c *domain.CallSettings) { c.Repeat = 0 }, "repeat", ""},
		{"repeat 6", func(c *domain.CallSettings) { c.Repeat = 6 }, "repeat", ""},
		{"rate low", func(c *domain.CallSettings) { c.Rate = 0.49 }, "rate", ""},
		{"rate high", func(c *domain.CallSettings) { c.Rate = 1.51 }, "rate", ""},
		{"unknown placeholder in speech", func(c *domain.CallSettings) { c.Speech = "Halo {pasien}" }, "speech", "unknown_placeholder"},
		{"unknown placeholder in screen", func(c *domain.CallSettings) { c.Screen = "Ke {kamar}" }, "screen", "unknown_placeholder"},
		{"empty placeholder", func(c *domain.CallSettings) { c.Speech = "Halo {}" }, "speech", "unknown_placeholder"},
		{"unbalanced brace", func(c *domain.CallSettings) { c.Speech = "Halo {nama" }, "speech", "unknown_placeholder"},
		{"placeholder case matters", func(c *domain.CallSettings) { c.Speech = "Halo {Nama}" }, "speech", "unknown_placeholder"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base
			tt.mod(&c)
			fieldErr(t, errOf(e.svc.SaveCallSettings(ctx, doctor, c)), tt.field, tt.code)
		})
	}
	for _, ok := range []domain.CallSettings{
		{Speech: "{nama} {dokter} {ruang} {nama}", Repeat: 1, Rate: 0.5},
		{Speech: strings.Repeat("a", 300), Repeat: 5, Rate: 1.5},
	} {
		if _, err := e.svc.SaveCallSettings(ctx, doctor, ok); err != nil {
			t.Errorf("valid settings rejected: %v", err)
		}
	}
}

func TestIntegrations(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	if _, err := e.svc.Integrations(ctx, patient); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("patient list: %v", err)
	}
	list, err := e.svc.Integrations(ctx, finance) // any staff role reads
	if err != nil || len(list) != len(service.Catalogue) || list[0].Key != "satusehat" || list[0].Connected {
		t.Fatalf("list: %v %+v", err, list)
	}

	// Facility scope: admins only.
	if _, err := e.svc.SetIntegration(ctx, doctor, "satusehat", true); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("doctor facility app: %v", err)
	}
	c, err := e.svc.SetIntegration(ctx, admin, "satusehat", true)
	if err != nil || !c.Connected || c.ConnectedAt == nil || !c.ConnectedAt.Equal(fixedNow) {
		t.Fatalf("connect: %v %+v", err, c)
	}
	// Visible to every member of the facility, not to another facility.
	if list, _ := e.svc.Integrations(ctx, doctor); !list[0].Connected {
		t.Fatal("facility connection invisible to a doctor")
	}
	if list, _ := e.svc.Integrations(ctx, who(admin.UserID, facB, domain.RoleAdmin)); list[0].Connected {
		t.Fatal("facility connection leaked to another facility")
	}
	// User scope: the caller's own, any staff role, invisible to colleagues.
	if _, err := e.svc.SetIntegration(ctx, doctor, "google_calendar", true); err != nil {
		t.Fatalf("doctor calendar: %v", err)
	}
	cal := func(p authctx.Principal) bool {
		l, _ := e.svc.Integrations(ctx, p)
		for _, i := range l {
			if i.Key == "google_calendar" {
				return i.Connected
			}
		}
		return false
	}
	if !cal(doctor) || cal(doctor2) || cal(admin) {
		t.Fatalf("calendar visibility: doctor=%v doctor2=%v admin=%v", cal(doctor), cal(doctor2), cal(admin))
	}
	// Errors.
	if _, err := e.svc.SetIntegration(ctx, admin, "nope", true); !errors.Is(err, domain.ErrIntegrationNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := e.svc.SetIntegration(ctx, admin, "medikmu_lab", true); !errors.Is(err, domain.ErrIntegrationClosed) {
		t.Fatalf("unlaunched: %v", err)
	}
	if _, err := e.svc.SetIntegration(ctx, admin, "medikmu_lab", false); err != nil {
		t.Fatalf("disconnecting an unlaunched app: %v", err)
	}
	// Reconnecting keeps the original time; disconnecting clears it.
	first := c.ConnectedAt
	again, _ := e.svc.SetIntegration(ctx, admin, "satusehat", true)
	if !again.ConnectedAt.Equal(*first) {
		t.Fatalf("connected_at moved: %v vs %v", again.ConnectedAt, first)
	}
	off, err := e.svc.SetIntegration(ctx, admin, "satusehat", false)
	if err != nil || off.Connected || off.ConnectedAt != nil {
		t.Fatalf("disconnect: %v %+v", err, off)
	}
	want := "[integration.connect integration.connect integration.disconnect integration.connect integration.disconnect]"
	if got := fmt.Sprint(e.audit.Actions()); got != want {
		t.Fatalf("audit = %s, want %s", got, want)
	}
}
