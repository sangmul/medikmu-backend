package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/doctors/doctorstest"
	"github.com/sangmul/medikmu-backend/internal/doctors/domain"
	"github.com/sangmul/medikmu-backend/internal/doctors/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	facA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	adminID = "10000000-0000-4000-8000-000000000001"
	drAnin  = "20000000-0000-4000-8000-000000000001"
	drTiara = "20000000-0000-4000-8000-000000000002"
	nurseID = "30000000-0000-4000-8000-000000000001"
	pharmID = "30000000-0000-4000-8000-000000000002"
	finID   = "30000000-0000-4000-8000-000000000003"
	staffID = "30000000-0000-4000-8000-000000000004"
	drOther = "20000000-0000-4000-8000-0000000000bb" // doctor of facility B only
)

type env struct {
	svc   *service.Service
	store *doctorstest.MemStore
	audit *audit.Memory
}

func newEnv(opts ...service.Option) *env {
	st := doctorstest.NewMemStore()
	t0 := time.Date(2026, 1, 12, 3, 10, 0, 0, time.UTC)
	st.AddMember(facA, adminID, "admin", "Admin Klinik", "admin@a.test", t0)
	st.AddMember(facA, drAnin, "doctor", "dr. Anindya Prameswari, Sp.A", "anindya@a.test", t0)
	st.AddMember(facA, drTiara, "doctor", "dr. Tiara Dewi", "tiara@a.test", t0.Add(time.Hour))
	st.AddMember(facA, nurseID, "nurse", "Ners", "n@a.test", t0)
	st.AddMember(facB, drOther, "doctor", "dr. Lain", "lain@b.test", t0)
	au := &audit.Memory{}
	return &env{svc: service.New(st, au, opts...), store: st, audit: au}
}

func who(user, facility, role string) authctx.Principal {
	return authctx.Principal{UserID: user, FacilityID: facility, Role: role}
}

func valid() domain.Profile {
	return domain.Profile{
		Phone: "+6281211223344", Specialty: "pediatrics", Title: "Pediatrician", Bio: "Child health.",
		STRNumber: "3174012345678901", STRExpiry: "2029-05-30", SIPNumber: "503/0881/SIP-D/2024", SIPExpiry: "2029-05-30",
		SlotMinutes: 30, FeeInPersonIDR: 150000, FeeVideoIDR: 120000, Bookable: true, ListedPublicly: false,
	}
}

func fieldErr(t *testing.T, err error, field string) {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || ve.Fields[field] == "" {
		t.Fatalf("want validation error on %q, got %v", field, err)
	}
}

func TestRoles(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	cases := []struct {
		name         string
		p            authctx.Principal
		target       string
		wantRead     error
		wantEdit     error
		editsOwnOnly bool
	}{
		{"admin", who(adminID, facA, "admin"), drAnin, nil, nil, false},
		{"doctor self", who(drAnin, facA, "doctor"), drAnin, nil, nil, false},
		{"doctor other", who(drTiara, facA, "doctor"), drAnin, nil, domain.ErrForbidden, false},
		{"nurse", who(nurseID, facA, "nurse"), drAnin, nil, domain.ErrForbidden, false},
		{"staff", who(staffID, facA, "staff"), drAnin, nil, domain.ErrForbidden, false},
		{"pharmacist", who(pharmID, facA, "pharmacist"), drAnin, domain.ErrForbidden, domain.ErrForbidden, false},
		{"finance", who(finID, facA, "finance"), drAnin, domain.ErrForbidden, domain.ErrForbidden, false},
		{"no facility", who(adminID, "", ""), drAnin, domain.ErrForbidden, domain.ErrForbidden, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := e.svc.List(ctx, c.p, service.ListInput{}); !errors.Is(err, c.wantRead) {
				t.Fatalf("list: want %v, got %v", c.wantRead, err)
			}
			if _, err := e.svc.Get(ctx, c.p, c.target); !errors.Is(err, c.wantRead) {
				t.Fatalf("get: want %v, got %v", c.wantRead, err)
			}
			if _, err := e.svc.Update(ctx, c.p, c.target, valid()); !errors.Is(err, c.wantEdit) {
				t.Fatalf("update: want %v, got %v", c.wantEdit, err)
			}
		})
	}
}

func TestListDefaultsFilterAndPaging(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	admin := who(adminID, facA, "admin")

	page, err := e.svc.List(ctx, admin, service.ListInput{})
	if err != nil || len(page.Doctors) != 2 || page.Next != nil {
		t.Fatalf("list: %v %+v", err, page)
	}
	// Ordered by name, profile defaults for doctors without a row.
	d := page.Doctors[0]
	if d.UserID != drAnin || d.Specialty != "general_practice" || d.SlotMinutes != 30 || d.Bookable || !d.UpdatedAt.IsZero() {
		t.Fatalf("defaults: %+v", d)
	}

	if _, err := e.svc.Update(ctx, admin, drAnin, valid()); err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	for _, c := range []struct {
		name string
		in   service.ListInput
		want []string
	}{
		{"specialty", service.ListInput{Specialty: "pediatrics"}, []string{drAnin}},
		{"bookable true", service.ListInput{Bookable: &yes}, []string{drAnin}},
		{"bookable false", service.ListInput{Bookable: &no}, []string{drTiara}},
		{"name search", service.ListInput{Query: "tiara"}, []string{drTiara}},
		{"search wildcard is literal", service.ListInput{Query: "%"}, nil},
	} {
		page, err := e.svc.List(ctx, admin, c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []string
		for _, d := range page.Doctors {
			got = append(got, d.UserID)
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Fatalf("%s: want %v, got %v", c.name, c.want, got)
		}
	}

	_, err = e.svc.List(ctx, admin, service.ListInput{Specialty: "wizardry"})
	fieldErr(t, err, "specialty")

	p1, err := e.svc.List(ctx, admin, service.ListInput{Limit: 1})
	if err != nil || len(p1.Doctors) != 1 || p1.Next == nil {
		t.Fatalf("page 1: %v %+v", err, p1)
	}
	p2, err := e.svc.List(ctx, admin, service.ListInput{Limit: 1, Cursor: p1.Next})
	if err != nil || len(p2.Doctors) != 1 || p2.Doctors[0].UserID != drTiara || p2.Next != nil {
		t.Fatalf("page 2: %v %+v", err, p2)
	}
}

func TestUpdateValidation(t *testing.T) {
	e := newEnv()
	admin := who(adminID, facA, "admin")
	long := strings.Repeat("x", 1001)
	cases := []struct {
		name  string
		edit  func(*domain.Profile)
		field string
	}{
		{"unknown specialty", func(p *domain.Profile) { p.Specialty = "x" }, "specialty"},
		{"slot minutes", func(p *domain.Profile) { p.SlotMinutes = 25 }, "slot_minutes"},
		{"slot zero", func(p *domain.Profile) { p.SlotMinutes = 0 }, "slot_minutes"},
		{"bio too long", func(p *domain.Profile) { p.Bio = long }, "bio"},
		{"phone", func(p *domain.Profile) { p.Phone = "abc" }, "phone"},
		{"negative fee", func(p *domain.Profile) { p.FeeVideoIDR = -1 }, "fee_video_idr"},
		{"huge fee", func(p *domain.Profile) { p.FeeInPersonIDR = domain.MaxFeeIDR + 1 }, "fee_in_person_idr"},
		{"bad date", func(p *domain.Profile) { p.STRExpiry = "30-05-2029" }, "str_expiry"},
		{"sip year before str year", func(p *domain.Profile) { p.SIPExpiry = "2028-01-01" }, "sip_expiry"},
		{"bookable needs STR", func(p *domain.Profile) { p.STRNumber = "" }, "str_number"},
		{"bookable needs SIP", func(p *domain.Profile) { p.SIPNumber = "  " }, "sip_number"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := valid()
			c.edit(&p)
			_, err := e.svc.Update(context.Background(), admin, drAnin, p)
			fieldErr(t, err, c.field)
		})
	}
	// Not bookable: licences are optional.
	p := valid()
	p.Bookable, p.STRNumber, p.SIPNumber = false, "", ""
	if _, err := e.svc.Update(context.Background(), admin, drAnin, p); err != nil {
		t.Fatalf("non-bookable without licences: %v", err)
	}
	if len(e.audit.Entries) != 1 {
		t.Fatalf("invalid updates must not be audited: %d entries", len(e.audit.Entries))
	}
}

type hours map[string]bool

func (h hours) HasHours(_ context.Context, facilityID, userID string) (bool, error) {
	return h[facilityID+"/"+userID], nil
}

func TestBookableHoursRule(t *testing.T) {
	ctx := context.Background()
	admin := who(adminID, facA, "admin")

	// Default (no checker wired yet): the hours rule is not enforced.
	if _, err := newEnv().svc.Update(ctx, admin, drAnin, valid()); err != nil {
		t.Fatalf("no checker: %v", err)
	}

	h := hours{}
	e := newEnv(service.WithHours(h))
	_, err := e.svc.Update(ctx, admin, drAnin, valid())
	fieldErr(t, err, "bookable")

	h[facA+"/"+drAnin] = true
	if _, err := e.svc.Update(ctx, admin, drAnin, valid()); err != nil {
		t.Fatalf("with hours: %v", err)
	}
	// Not bookable never needs hours.
	p := valid()
	p.Bookable = false
	if _, err := e.svc.Update(ctx, admin, drTiara, p); err != nil {
		t.Fatalf("non-bookable: %v", err)
	}
}

func TestFacilityIsolation(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	adminB := who("10000000-0000-4000-8000-0000000000bb", facB, "admin")

	if _, err := e.svc.Get(ctx, adminB, drAnin); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("B reads A's doctor: want not found, got %v", err)
	}
	if _, err := e.svc.Update(ctx, adminB, drAnin, valid()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("B edits A's doctor: want not found, got %v", err)
	}
	page, err := e.svc.List(ctx, adminB, service.ListInput{})
	if err != nil || len(page.Doctors) != 1 || page.Doctors[0].UserID != drOther {
		t.Fatalf("B's list leaks A: %v %+v", err, page)
	}
	// A's admin cannot reach B's doctor, and a non-doctor member is not a doctor.
	adminA := who(adminID, facA, "admin")
	if _, err := e.svc.Get(ctx, adminA, drOther); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("A reads B's doctor: %v", err)
	}
	if _, err := e.svc.Get(ctx, adminA, nurseID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("nurse is not a doctor: %v", err)
	}
	if _, err := e.svc.Get(ctx, adminA, "not-a-uuid"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	// A removed member's profile is hidden.
	if _, err := e.svc.Update(ctx, adminA, drTiara, valid()); err != nil {
		t.Fatal(err)
	}
	e.store.RemoveMember(facA, drTiara)
	if _, err := e.svc.Get(ctx, adminA, drTiara); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("removed member still visible: %v", err)
	}
}

func TestAuditHasIDsOnly(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	p := valid()
	if _, err := e.svc.Update(ctx, who(drAnin, facA, "doctor"), drAnin, p); err != nil {
		t.Fatal(err)
	}
	if len(e.audit.Entries) != 1 {
		t.Fatalf("want 1 audit entry, got %d", len(e.audit.Entries))
	}
	got := e.audit.Entries[0]
	if got.Action != "doctor.profile.update" || got.FacilityID != facA || got.ActorID != drAnin || got.ResourceID != drAnin {
		t.Fatalf("audit entry: %+v", got)
	}
	dump := fmt.Sprintf("%+v", got)
	for _, secret := range []string{p.STRNumber, p.SIPNumber, p.Bio, p.Phone} {
		if strings.Contains(dump, secret) {
			t.Fatalf("audit entry leaks %q: %s", secret, dump)
		}
	}
	// Fail closed.
	e.audit.Err = errors.New("db down")
	if _, err := e.svc.Update(ctx, who(adminID, facA, "admin"), drAnin, p); err == nil {
		t.Fatal("update must fail when the audit write fails")
	}
}

func TestUpdateRoundTrip(t *testing.T) {
	e := newEnv(service.WithClock(func() time.Time { return time.Date(2026, 11, 20, 8, 15, 0, 0, time.UTC) }))
	ctx := context.Background()
	saved, err := e.svc.Update(ctx, who(adminID, facA, "admin"), drAnin, valid())
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.Get(ctx, who(nurseID, facA, "nurse"), drAnin)
	if err != nil || got != saved || got.STRNumber != "3174012345678901" || got.UpdatedAt.Day() != 20 {
		t.Fatalf("round trip: %v %+v", err, got)
	}
}

func TestRegisteredCredentialsReadThroughAndSatisfyBookable(t *testing.T) {
	ctx := context.Background()
	admin := who(adminID, facA, "admin")
	e := newEnv()
	e.store.SetCredentials(drAnin, "3174012345678901", "503/0881/SIP-D/2024")

	got, err := e.svc.Get(ctx, admin, drAnin)
	if err != nil || got.STRNumber != "3174012345678901" || got.SIPNumber != "503/0881/SIP-D/2024" {
		t.Fatalf("read-through: %v %+v", err, got)
	}
	tests := []struct {
		name     string
		str, sip string
		bookable bool
		wantErr  string
	}{
		{"blank numbers fall back to registered ones", "", "", true, ""},
		{"explicit numbers are kept", "3174012345678999", "SIP-X", true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := valid()
			p.STRNumber, p.SIPNumber, p.STRExpiry, p.SIPExpiry, p.Bookable = tc.str, tc.sip, "", "", tc.bookable
			d, err := e.svc.Update(ctx, admin, drAnin, p)
			if err != nil || !d.Bookable || d.STRNumber == "" || d.SIPNumber == "" {
				t.Fatalf("update: %v %+v", err, d)
			}
		})
	}
	// A doctor with no registered numbers still cannot be bookable.
	p := valid()
	p.STRNumber, p.SIPNumber = "", ""
	_, err = e.svc.Update(ctx, admin, drTiara, p)
	fieldErr(t, err, "str_number")
}
