package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/compliance/domain"
	"github.com/sangmul/medikmu-backend/internal/compliance/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	fac   = "11111111-1111-4111-8111-111111111111"
	other = "22222222-2222-4222-8222-222222222222"
	drID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	nuID  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	phID  = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	stID  = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
)

type fakeStore struct {
	profiles map[string]domain.Profile
	docs     map[string]map[string]domain.Doc
}

func newStore() *fakeStore {
	return &fakeStore{profiles: map[string]domain.Profile{}, docs: map[string]map[string]domain.Doc{}}
}
func (f *fakeStore) Profile(_ context.Context, id string) (domain.Profile, bool, error) {
	p, ok := f.profiles[id]
	return p, ok, nil
}
func (f *fakeStore) SaveProfile(_ context.Context, id, _ string, p domain.Profile) error {
	f.profiles[id] = p
	return nil
}
func (f *fakeStore) Docs(_ context.Context, id string) ([]domain.Doc, error) {
	var out []domain.Doc
	for _, d := range f.docs[id] {
		out = append(out, d)
	}
	return out, nil
}
func (f *fakeStore) SaveDoc(_ context.Context, id, _ string, d domain.Doc) error {
	if f.docs[id] == nil {
		f.docs[id] = map[string]domain.Doc{}
	}
	f.docs[id][d.Kind] = d
	return nil
}
func (f *fakeStore) DeleteDoc(_ context.Context, id, kind string) error {
	delete(f.docs[id], kind)
	return nil
}

type fakeFacs struct{ kind string }

func (f fakeFacs) Kind(context.Context, string) (string, error) { return f.kind, nil }

type fakeTeam struct{}

func (fakeTeam) Members(_ context.Context, id string) ([]domain.Member, error) {
	if id != fac {
		return nil, nil
	}
	return []domain.Member{{UserID: drID, FullName: "dr. Anindya", Role: "doctor"}, {UserID: nuID, FullName: "Ns. Dewi", Role: "nurse"}, {UserID: phID, FullName: "Apt. Rudi", Role: "pharmacist"}, {UserID: stID, FullName: "Front", Role: "staff"}}, nil
}

type fakeCreds struct {
	m map[string]map[string]domain.Permit
}

func (f *fakeCreds) Permits(_ context.Context, ids []string) (map[string]map[string]domain.Permit, error) {
	return f.m, nil
}
func (f *fakeCreds) SetPermits(_ context.Context, id string, p map[string]domain.Permit) error {
	f.m[id] = p
	return nil
}

type fakeFiles struct{ err error }

func (f fakeFiles) AttachToFacility(context.Context, string, string, string, []string) error {
	return f.err
}

type rec struct{ actions []string }

func (r *rec) Record(_ context.Context, e audit.Entry) error {
	r.actions = append(r.actions, e.Action)
	return nil
}

// 2026-12-19 10:00 WIB.
var now = time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)

func admin() authctx.Principal {
	return authctx.Principal{UserID: "u-admin", FacilityID: fac, Role: "admin"}
}
func role(r string) authctx.Principal {
	return authctx.Principal{UserID: "u-" + r, FacilityID: fac, Role: r}
}

func newSvc(kind string, files error) (*service.Service, *fakeStore, *fakeCreds, *rec) {
	st, cr, r := newStore(), &fakeCreds{m: map[string]map[string]domain.Permit{}}, &rec{}
	return service.New(st, fakeFacs{kind}, fakeTeam{}, cr, r, service.WithClock(func() time.Time { return now }), service.WithFiles(fakeFiles{files})), st, cr, r
}

func invalid(t *testing.T, err error, field string) {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want validation error on %s, got %v", field, err)
	}
	if _, ok := ve.Fields[field]; !ok {
		t.Fatalf("want field %s in %v", field, ve.Fields)
	}
}

func TestProfileRolesKindAndValidation(t *testing.T) {
	ctx := context.Background()
	svc, _, _, r := newSvc("clinic", nil)
	if p, err := svc.Profile(ctx, role("finance")); err != nil || p.Surgery != "none" {
		t.Fatalf("default profile: %+v %v", p, err)
	}
	if _, err := svc.Profile(ctx, role("nurse")); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse read: %v", err)
	}
	if _, err := svc.SaveProfile(ctx, role("doctor"), domain.Profile{Surgery: "none"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("doctor write: %v", err)
	}
	cases := []struct {
		name  string
		p     domain.Profile
		field string
	}{
		{"surgery", domain.Profile{Surgery: "huge"}, "surgery"},
		{"inpatient without beds", domain.Profile{Surgery: "none", Inpatient: true}, "beds"},
		{"beds too many", domain.Profile{Surgery: "none", Beds: 2001}, "beds"},
		{"count", domain.Profile{Surgery: "none", Midwives: 1000}, "midwives"},
		{"bad date", domain.Profile{Surgery: "none", PermitDate: "2025-02-30"}, "permit_date"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.SaveProfile(ctx, admin(), c.p)
			invalid(t, err, c.field)
		})
	}
	if _, err := svc.SaveProfile(ctx, admin(), domain.Profile{Surgery: "minor", Inpatient: true, Beds: 4}); err != nil {
		t.Fatal(err)
	}
	if len(r.actions) != 1 || r.actions[0] != "compliance.profile.update" {
		t.Fatalf("audit: %v", r.actions)
	}
	hosp, _, _, _ := newSvc("hospital", nil)
	if _, err := hosp.Profile(ctx, admin()); !errors.Is(err, domain.ErrNotApplicable) {
		t.Fatalf("hospital: %v", err)
	}
	if _, _, err := hosp.Docs(ctx, admin()); !errors.Is(err, domain.ErrNotApplicable) {
		t.Fatalf("hospital docs: %v", err)
	}
}

func TestSaveDocRules(t *testing.T) {
	ctx := context.Background()
	svc, st, _, r := newSvc("clinic", nil)
	cases := []struct {
		name  string
		kind  string
		in    service.DocInput
		field string
	}{
		{"future date", "sop", service.DocInput{Reference: "x", Date: "2026-12-20"}, "date"},
		{"unreal date", "sop", service.DocInput{Reference: "x", Date: "2026-13-01"}, "date"},
		{"until on kind without end", "sop", service.DocInput{Reference: "x", Until: "2027-01-01"}, "until"},
		{"until before date", "puskesmas", service.DocInput{Reference: "x", Date: "2026-06-01", Until: "2026-05-31"}, "until"},
		{"until beyond 15 years", "puskesmas", service.DocInput{Reference: "x", Until: "2041-12-20"}, "until"},
		{"long note", "puskesmas", service.DocInput{Reference: "x", Note: string(make([]rune, 301))}, "note"},
		{"bad file id", "puskesmas", service.DocInput{Reference: "x", FileID: "nope"}, "file_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "long note" {
				c.in.Note = string(repeat('a', 301))
			}
			_, err := svc.SaveDoc(ctx, admin(), c.kind, c.in)
			invalid(t, err, c.field)
		})
	}
	if _, err := svc.SaveDoc(ctx, admin(), "nope", service.DocInput{Reference: "x"}); !errors.Is(err, domain.ErrUnknownKind) {
		t.Fatalf("unknown kind: %v", err)
	}
	if _, err := svc.SaveDoc(ctx, role("doctor"), "sop", service.DocInput{Reference: "x"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("doctor write: %v", err)
	}
	if _, err := svc.SaveDoc(ctx, admin(), "puskesmas", service.DocInput{Reference: " Surat 1 ", Date: "2026-12-19", Until: "2041-12-19"}); err != nil {
		t.Fatalf("today and 15 years exactly are allowed: %v", err)
	}
	v, err := svc.SaveDoc(ctx, admin(), "sop", service.DocInput{Reference: "SOP v2"})
	if err != nil || v.State != "valid" {
		t.Fatalf("sop: %+v %v", v, err)
	}
	v, err = svc.SaveDoc(ctx, admin(), "sop", service.DocInput{Reference: "  "})
	if err != nil || v.State != "none" || len(st.docs[fac]) != 1 {
		t.Fatalf("empty reference removes: %+v %v", v, err)
	}
	if len(r.actions) != 3 {
		t.Fatalf("audit rows: %v", r.actions)
	}
	rejected, _, _, _ := newSvc("clinic", service.ErrFileRejected)
	_, err = rejected.SaveDoc(ctx, admin(), "sop", service.DocInput{Reference: "x", FileID: drID})
	invalid(t, err, "file_id")
}

func repeat(r rune, n int) []rune {
	out := make([]rune, n)
	for i := range out {
		out[i] = r
	}
	return out
}

func TestDocStatesAroundTheEdge(t *testing.T) {
	// today is 2026-12-19: 60 days left is 2027-02-17.
	cases := []struct {
		until string
		state string
		days  int
	}{
		{"2027-02-18", "valid", 61},
		{"2027-02-17", "expiring", 60},
		{"2026-12-19", "expiring", 0},
		{"2026-12-18", "expired", -1},
		{"", "no_end", 0},
	}
	ctx := context.Background()
	for _, c := range cases {
		svc, st, _, _ := newSvc("clinic", nil)
		st.docs[fac] = map[string]domain.Doc{"puskesmas": {Kind: "puskesmas", Reference: "r", Until: c.until}}
		docs, alerts, err := svc.Docs(ctx, role("doctor"))
		if err != nil || len(docs) != 5 {
			t.Fatalf("docs: %d %v", len(docs), err)
		}
		var got service.DocView
		for _, d := range docs {
			if d.Kind == "puskesmas" {
				got = d
			}
		}
		if got.State != c.state {
			t.Errorf("until %q: state %s want %s", c.until, got.State, c.state)
		}
		if c.until != "" && *got.DaysLeft != c.days {
			t.Errorf("until %q: days %d want %d", c.until, *got.DaysLeft, c.days)
		}
		wantAlerts := 0
		if c.state == "expiring" || c.state == "expired" {
			wantAlerts = 1
		}
		if len(alerts) != wantAlerts {
			t.Errorf("until %q: alerts %d want %d", c.until, len(alerts), wantAlerts)
		}
	}
}

func TestPermitsStatusAndCount(t *testing.T) {
	ctx := context.Background()
	svc, _, cr, _ := newSvc("clinic", nil)
	cr.m[drID] = map[string]domain.Permit{"str": {Number: "123", End: "2029-08-31"}, "sip": {Number: "503/1", End: "2027-02-17"}} // valid, expiring (60)
	cr.m[nuID] = map[string]domain.Permit{"sip": {Number: "SIP-P"}}                                                               // missing str, no_date sip
	cr.m[phID] = map[string]domain.Permit{"stra": {Number: "S1", End: "2026-12-18"}}                                              // expired; sipa missing
	res, err := svc.Permits(ctx, role("finance"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.People) != 3 {
		t.Fatalf("staff role must not be listed: %d", len(res.People))
	}
	if res.AlertCount != 2 {
		t.Errorf("alert_count %d want 2 (expiring + expired)", res.AlertCount)
	}
	if res.Issues != 5 {
		t.Errorf("issues %d want 5 (everything except the valid STR)", res.Issues)
	}
	if res.People[0].Name != "Apt. Rudi" || res.People[2].Name != "Ns. Dewi" {
		t.Errorf("sorted by name: %+v", res.People)
	}
	if _, err := svc.Permits(ctx, role("doctor")); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("doctor read: %v", err)
	}
}

func TestSavePermits(t *testing.T) {
	ctx := context.Background()
	svc, _, cr, r := newSvc("clinic", nil)
	p := func(n, e string) service.PermitPatch {
		return service.PermitPatch{NumberSet: true, Number: n, EndSet: true, End: e}
	}
	if _, err := svc.SavePermits(ctx, role("finance"), drID, nil); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finance write: %v", err)
	}
	if _, err := svc.SavePermits(ctx, admin(), other, nil); !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("non member: %v", err)
	}
	if _, err := svc.SavePermits(ctx, admin(), stID, nil); !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("role without permits behaves as not listed: %v", err)
	}
	_, err := svc.SavePermits(ctx, admin(), drID, map[string]service.PermitPatch{"stra": p("1", "")})
	invalid(t, err, "stra")
	_, err = svc.SavePermits(ctx, admin(), drID, map[string]service.PermitPatch{"sip": {EndSet: true, End: "2027-01-01"}})
	invalid(t, err, "sip_end")
	_, err = svc.SavePermits(ctx, admin(), drID, map[string]service.PermitPatch{"sip": p("1", "2041-12-20")})
	invalid(t, err, "sip_end")
	_, err = svc.SavePermits(ctx, admin(), drID, map[string]service.PermitPatch{"sip": p("1", "2027-02-30")})
	invalid(t, err, "sip_end")
	got, err := svc.SavePermits(ctx, admin(), drID, map[string]service.PermitPatch{"sip": p("503/1", "2027-02-17"), "str": {NumberSet: true, Number: "999"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Permits[0].Status != "no_date" || got.Permits[1].Status != "expiring" || cr.m[drID]["sip"].Number != "503/1" {
		t.Fatalf("saved: %+v", got)
	}
	// An untouched kind keeps its stored value on a later partial update.
	if _, err := svc.SavePermits(ctx, admin(), drID, map[string]service.PermitPatch{"sip": {EndSet: true, End: "2028-01-01"}}); err != nil {
		t.Fatal(err)
	}
	if cr.m[drID]["str"].Number != "999" {
		t.Fatalf("str lost: %+v", cr.m[drID])
	}
	if len(r.actions) != 2 || r.actions[0] != "compliance.permit.save" {
		t.Fatalf("audit: %v", r.actions)
	}
}

func TestSummary(t *testing.T) {
	ctx := context.Background()
	svc, st, cr, _ := newSvc("clinic", nil)
	cr.m[drID] = map[string]domain.Permit{"str": {Number: "1", End: "2026-12-01"}}
	st.docs[fac] = map[string]domain.Doc{"puskesmas": {Kind: "puskesmas", Reference: "r", Until: "2026-12-20"}}
	s, err := svc.Summary(ctx, admin())
	if err != nil || s.PermitAlerts != 1 || s.DocAlerts != 1 {
		t.Fatalf("summary: %+v %v", s, err)
	}
	if _, err := svc.Summary(ctx, role("finance")); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finance: %v", err)
	}
}
