package service_test

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/consent/domain"
	"github.com/sangmul/medikmu-backend/internal/consent/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	fac     = "11111111-1111-4111-8111-111111111111"
	pat     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	foreign = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

type fakeStore struct {
	rows []domain.Consent
	n    int
}

func (f *fakeStore) Insert(_ context.Context, c domain.Consent) (domain.Consent, error) {
	f.n++
	c.ID = "00000000-0000-4000-8000-00000000000" + string(rune('0'+f.n))
	f.rows = append(f.rows, c)
	return c, nil
}
func (f *fakeStore) ByID(_ context.Context, facID, id string) (domain.Consent, error) {
	for _, c := range f.rows {
		if c.ID == id && c.FacilityID == facID {
			return c, nil
		}
	}
	return domain.Consent{}, domain.ErrNotFound
}
func (f *fakeStore) List(_ context.Context, facID string, fl domain.Filter) (domain.Page, error) {
	var out []domain.Consent
	for _, c := range f.rows {
		if c.FacilityID != facID || (fl.PatientID != "" && c.PatientID != fl.PatientID) {
			continue
		}
		switch fl.Status {
		case domain.StatusActive:
			if !c.Active(fl.Today) {
				continue
			}
		case domain.StatusInactive:
			if c.Active(fl.Today) {
				continue
			}
		}
		out = append(out, c)
	}
	return domain.Page{Consents: out}, nil
}
func (f *fakeStore) ActiveByType(_ context.Context, facID, patID, today string) (map[string]domain.Consent, error) {
	out := map[string]domain.Consent{}
	for _, c := range f.rows {
		if c.FacilityID == facID && c.PatientID == patID && c.Active(today) {
			out[c.Type] = c
		}
	}
	return out, nil
}
func (f *fakeStore) Withdraw(_ context.Context, facID, id, userID, reason string, at time.Time) (domain.Consent, error) {
	for i, c := range f.rows {
		if c.ID == id && c.FacilityID == facID {
			if c.Withdrawn != nil {
				return domain.Consent{}, domain.ErrAlreadyWithdrawn
			}
			f.rows[i].Withdrawn = &domain.Withdrawal{At: at, By: userID, Reason: reason}
			return f.rows[i], nil
		}
	}
	return domain.Consent{}, domain.ErrNotFound
}

type fakePatients struct{}

func (fakePatients) Name(_ context.Context, _, _, _, id string) (string, error) {
	if id == pat {
		return "Rendra Wijaya", nil
	}
	return "", domain.ErrPatientNotFound
}

type rec struct{ actions []string }

func (r *rec) Record(_ context.Context, e audit.Entry) error {
	r.actions = append(r.actions, e.Action)
	return nil
}

var clock = time.Date(2026, 11, 29, 4, 10, 0, 0, time.UTC) // 11:10 WIB

func who(role string) authctx.Principal {
	return authctx.Principal{UserID: "u-" + role, FacilityID: fac, Role: role}
}

func newSvc() (*service.Service, *fakeStore, *rec) {
	st, r := &fakeStore{}, &rec{}
	return service.New(st, fakePatients{}, r, service.WithClock(func() time.Time { return clock })), st, r
}

func valid() service.GiveInput {
	return service.GiveInput{Type: "procedure", Scope: "Wound debridement", GivenBy: "Ibu Ratna", Relation: "Parent", Signature: "Ratna Kusuma", Witness: "Ns. Dewi"}
}

func TestGiveRules(t *testing.T) {
	ctx := context.Background()
	svc, st, r := newSvc()
	cases := []struct {
		name   string
		mutate func(*service.GiveInput)
		field  string
	}{
		{"unknown type", func(g *service.GiveInput) { g.Type = "x" }, "type"},
		{"missing given_by", func(g *service.GiveInput) { g.GivenBy = " " }, "given_by"},
		{"short signature", func(g *service.GiveInput) { g.Signature = "Ra" }, "signature"},
		{"missing witness", func(g *service.GiveInput) { g.Witness = "" }, "witness"},
		{"procedure needs scope", func(g *service.GiveInput) { g.Scope = "" }, "scope"},
		{"bad relation", func(g *service.GiveInput) { g.Relation = "Friend" }, "relation"},
		{"someone else with the patient's own name", func(g *service.GiveInput) { g.GivenBy = " rendra wijaya " }, "given_by"},
		{"until before today", func(g *service.GiveInput) { g.Until = "2026-11-28" }, "until"},
		{"until not a date", func(g *service.GiveInput) { g.Until = "2026-02-30" }, "until"},
		{"custom statement on a non procedure", func(g *service.GiveInput) { g.Type = "treatment"; g.Statement = "custom" }, "statement"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := valid()
			c.mutate(&in)
			_, err := svc.Give(ctx, who("nurse"), pat, in)
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || ve.Fields[c.field] == "" {
				t.Fatalf("want validation error on %s, got %v", c.field, err)
			}
		})
	}
	if len(st.rows) != 0 || len(r.actions) != 0 {
		t.Fatal("a rejected consent must leave no row and no audit entry")
	}

	// A patient who signs for themselves may use their own name; until today is allowed.
	self := valid()
	self.Type, self.Scope, self.GivenBy, self.Relation, self.Until = "treatment", "", "Rendra Wijaya", "Patient", "2026-11-29"
	c, err := svc.Give(ctx, who("staff"), pat, self)
	if err != nil || c.Statement != domain.Templates[0].Text || c.Date != "2026-11-29" || c.RecordedBy.ID != "u-staff" {
		t.Fatalf("self consent: %+v %v", c, err)
	}
	// A custom statement is kept for a procedure.
	proc := valid()
	proc.Statement = "Custom wording for this surgery."
	c, err = svc.Give(ctx, who("doctor"), pat, proc)
	if err != nil || c.Statement != proc.Statement {
		t.Fatalf("custom statement: %+v %v", c, err)
	}
	if len(r.actions) != 2 || r.actions[0] != "consent.create" {
		t.Fatalf("audit: %v", r.actions)
	}
}

func TestRolesAndScoping(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newSvc()
	for _, role := range []string{"pharmacist", "finance"} {
		if _, err := svc.Give(ctx, who(role), pat, valid()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s give: %v", role, err)
		}
		if _, _, err := svc.Register(ctx, who(role), service.ListInput{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s register: %v", role, err)
		}
		if _, err := svc.Templates(ctx, who(role)); err != nil {
			t.Errorf("%s templates: %v", role, err)
		}
	}
	if _, err := svc.Give(ctx, who("doctor"), foreign, valid()); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("foreign patient: %v", err)
	}
	if _, err := svc.Give(ctx, who("doctor"), "nope", valid()); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := svc.Give(ctx, authctx.Principal{UserID: "p"}, pat, valid()); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("patient token: %v", err)
	}
}

func TestWithdrawnAndExpiredAreNeverActive(t *testing.T) {
	ctx := context.Background()
	svc, st, r := newSvc()
	in := valid()
	in.Type, in.Scope, in.Until = "treatment", "", "2026-11-30"
	c, err := svc.Give(ctx, who("nurse"), pat, in)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := svc.HasActive(ctx, fac, pat, "treatment")
	if err != nil || !ok {
		t.Fatalf("active today: %v %v", ok, err)
	}
	// The end day still counts; the day after does not (clock moves, the store is the same).
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{time.Date(2026, 11, 30, 16, 59, 0, 0, time.UTC), true}, // 23:59 WIB on the end day
		{time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC), false}, // 00:00 WIB the next day
	} {
		later := service.New(st, fakePatients{}, r, service.WithClock(func() time.Time { return tc.now }))
		got, _ := later.HasActive(ctx, fac, pat, "treatment")
		if got != tc.want {
			t.Errorf("at %s: active=%v want %v", tc.now, got, tc.want)
		}
	}
	if _, err := svc.Withdraw(ctx, who("nurse"), c.ID, "ab"); err == nil {
		t.Fatal("a 2 character reason must be rejected")
	}
	w, err := svc.Withdraw(ctx, who("nurse"), c.ID, "Parent changed their mind")
	if err != nil || w.Withdrawn == nil || w.Active(svc.Today()) {
		t.Fatalf("withdraw: %+v %v", w, err)
	}
	if _, err := svc.Withdraw(ctx, who("nurse"), c.ID, "again please"); !errors.Is(err, domain.ErrAlreadyWithdrawn) {
		t.Fatalf("second withdraw: %v", err)
	}
	if ok, _ := svc.HasActive(ctx, fac, pat, "treatment"); ok {
		t.Fatal("a withdrawn consent must not be active")
	}
	if _, err := svc.Withdraw(ctx, authctx.Principal{UserID: "x", FacilityID: "22222222-2222-4222-8222-222222222222", Role: "nurse"}, c.ID, "other facility"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other facility: %v", err)
	}
}

func TestPatientListAndCheck(t *testing.T) {
	ctx := context.Background()
	svc, _, r := newSvc()
	for _, typ := range []string{"treatment", "telemedicine"} {
		in := valid()
		in.Type, in.Scope = typ, ""
		if _, err := svc.Give(ctx, who("doctor"), pat, in); err != nil {
			t.Fatal(err)
		}
	}
	res, err := svc.ForPatient(ctx, who("doctor"), pat, service.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ActiveByType["treatment"] == "" || res.ActiveByType["procedure"] != "" || len(res.ActiveByType) != 5 {
		t.Fatalf("active_by_type: %v", res.ActiveByType)
	}
	no := false
	if res, _ := svc.ForPatient(ctx, who("doctor"), pat, service.ListInput{Active: &no}); len(res.Page.Consents) != 0 {
		t.Fatalf("active=false: %d", len(res.Page.Consents))
	}
	chk, err := svc.Check(ctx, who("pharmacist"), pat, "treatment")
	if err != nil || !chk.Active || chk.ConsentID == "" {
		t.Fatalf("check: %+v %v", chk, err)
	}
	if _, err := svc.Check(ctx, who("doctor"), pat, "bogus"); err == nil {
		t.Fatal("unknown type")
	}
	if _, err := svc.Check(ctx, who("doctor"), foreign, "treatment"); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("foreign patient: %v", err)
	}
	if _, _, err := svc.Register(ctx, who("nurse"), service.ListInput{Status: "weird"}); err == nil {
		t.Fatal("bad status")
	}
	if _, _, err := svc.Register(ctx, who("nurse"), service.ListInput{Query: "Rendra"}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(r.actions)
	want := []string{"consent.check", "consent.create", "consent.create", "consent.read", "consent.read", "consent.read"}
	if len(r.actions) != len(want) {
		t.Fatalf("audit: %v", r.actions)
	}
	for i := range want {
		if r.actions[i] != want[i] {
			t.Fatalf("audit: %v", r.actions)
		}
	}
}
