package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/privacy/domain"
	"github.com/sangmul/medikmu-backend/internal/privacy/service"
)

const (
	userA = "f0000000-0000-4000-8000-0000000000f1"
	memA  = "aa000000-0000-4000-8000-000000000001"
	memB  = "aa000000-0000-4000-8000-000000000002"
	facA  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

type fakeStore struct {
	domain.Store
	filter  domain.LogFilter
	codes   map[string]bool
	created int
	dup     int // collisions to report before accepting
}

func (f *fakeStore) AccessLog(_ context.Context, fl domain.LogFilter) (domain.LogPage, error) {
	f.filter = fl
	return domain.LogPage{}, nil
}

func (f *fakeStore) CreateCode(_ context.Context, _, _, _ string, _ []byte, _, _ time.Time) error {
	if f.dup > 0 {
		f.dup--
		return domain.ErrDuplicateCode
	}
	f.created++
	return nil
}

func (f *fakeStore) Redeem(_ context.Context, hash []byte, _, _ string, _ time.Time) (domain.Redeemed, error) {
	if f.codes[string(hash)] {
		return domain.Redeemed{MemberID: memA, Scope: "kia", FullName: "Salsabila"}, nil
	}
	return domain.Redeemed{}, domain.ErrCodeInvalid
}

type fakeMembers struct{ owned map[string]bool }

func (m fakeMembers) Owns(_ context.Context, user, member string) error {
	if user == userA && m.owned[member] {
		return nil
	}
	return domain.ErrFamilyMemberNotFound
}

func (m fakeMembers) PatientIDs(ctx context.Context, user, member string) ([]string, error) {
	if err := m.Owns(ctx, user, member); err != nil {
		return nil, err
	}
	return []string{"p-" + member}, nil
}

func (m fakeMembers) Links(context.Context, string, string) ([]domain.LinkInfo, error) {
	return nil, nil
}
func (m fakeMembers) MemberIDsOf(context.Context, string) ([]string, error) {
	return []string{memA, memB}, nil
}

func newSvc() (*service.Service, *fakeStore, *audit.Memory) {
	st := &fakeStore{codes: map[string]bool{}}
	au := &audit.Memory{}
	clock := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	return service.New(st, fakeMembers{owned: map[string]bool{memA: true, memB: true}}, au, service.WithClock(func() time.Time { return clock })), st, au
}

func patient() authctx.Principal { return authctx.Principal{UserID: userA} }

func TestAccessLogValidationAndScope(t *testing.T) {
	svc, st, _ := newSvc()
	var ve *domain.ValidationError
	for _, q := range []service.LogQuery{{From: "x"}, {To: "2026-1-1"}, {Limit: 101}, {Limit: -1}, {Cursor: "%%"}, {From: "2026-12-05", To: "2026-12-01"}} {
		if _, err := svc.AccessLog(t.Context(), patient(), q); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", q, err)
		}
	}
	if _, err := svc.AccessLog(t.Context(), patient(), service.LogQuery{From: "2026-12-01", To: "2026-12-01"}); err != nil {
		t.Fatal(err)
	}
	// `to` includes its whole day, read in Jakarta time (UTC+7).
	if st.filter.From.UTC() != time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC) || st.filter.To.UTC() != time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC) {
		t.Errorf("range: %v - %v", st.filter.From.UTC(), st.filter.To.UTC())
	}
	if st.filter.Limit != 20 || st.filter.ExcludeActorID != userA || len(st.filter.PatientMembers) != 2 || st.filter.PatientMembers["p-"+memA] != memA {
		t.Errorf("filter: %+v", st.filter)
	}
	if _, err := svc.AccessLog(t.Context(), patient(), service.LogQuery{FamilyMemberID: "aa000000-0000-4000-8000-0000000000ff"}); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("not owned: %v", err)
	}
	if _, err := svc.AccessLog(t.Context(), authctx.Principal{UserID: userA, FacilityID: facA, Role: "doctor"}, service.LogQuery{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
}

func TestCreateCode(t *testing.T) {
	svc, st, au := newSvc()
	c, err := svc.CreateCode(t.Context(), patient(), memA, "kia")
	if err != nil || len(c.Code) != 13 || !strings.HasPrefix(c.Code, "KIA-") || c.Code[8] != '-' || c.ExpiresAt.Sub(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)) != 10*time.Minute {
		t.Fatalf("code: %+v %v", c, err)
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "sharing_code.create" || strings.Contains(strings.Join(au.Actions(), ""), c.Code) {
		t.Errorf("audit: %+v", au.Entries)
	}
	for scope, prefix := range map[string]string{"records": "REC-", "all": "ALL-"} {
		if c, err := svc.CreateCode(t.Context(), patient(), memA, scope); err != nil || !strings.HasPrefix(c.Code, prefix) {
			t.Errorf("%s: %+v %v", scope, c, err)
		}
	}
	st.dup = 2
	if _, err := svc.CreateCode(t.Context(), patient(), memA, "kia"); err != nil {
		t.Errorf("collisions are retried: %v", err)
	}
	st.dup = 10
	if _, err := svc.CreateCode(t.Context(), patient(), memA, "kia"); err == nil {
		t.Error("endless collisions must fail")
	}
	var ve *domain.ValidationError
	if _, err := svc.CreateCode(t.Context(), patient(), memA, "x"); !errors.As(err, &ve) {
		t.Errorf("scope: %v", err)
	}
	if _, err := svc.CreateCode(t.Context(), authctx.Principal{UserID: "f0000000-0000-4000-8000-0000000000f2"}, memA, "kia"); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("stranger: %v", err)
	}
	if _, err := svc.CreateCode(t.Context(), patient(), "nope", "kia"); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("malformed: %v", err)
	}
}

func TestRedeemNormalizesAndRejects(t *testing.T) {
	svc, st, au := newSvc()
	staff := authctx.Principal{UserID: "e0000000-0000-4000-8000-000000000002", FacilityID: facA, Role: "staff"}
	st.codes[string(hash("KIA12345678"))] = true
	for _, in := range []string{"KIA-1234-5678", "kia 1234 5678", " KIA12345678 "} {
		if r, err := svc.Redeem(t.Context(), staff, in); err != nil || r.Scope != "kia" || r.Access != "read" {
			t.Errorf("%q: %+v %v", in, r, err)
		}
	}
	for _, in := range []string{"", "KIA-1234-567", "XYZ-1234-5678", "KIA-0000-0000", "REC-1234-5678"} {
		if _, err := svc.Redeem(t.Context(), staff, in); !errors.Is(err, domain.ErrCodeInvalid) {
			t.Errorf("%q: %v", in, err)
		}
	}
	for _, who := range []authctx.Principal{patient(), {UserID: staff.UserID, FacilityID: facA, Role: "pharmacist"}, {}} {
		if _, err := svc.Redeem(t.Context(), who, "KIA-1234-5678"); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%+v: %v", who, err)
		}
	}
	if got := countAction(au, "sharing_code.redeem"); got != 3 {
		t.Errorf("one audit row per redeem: %d", got)
	}
}

func countAction(a *audit.Memory, action string) int {
	n := 0
	for _, e := range a.Entries {
		if e.Action == action {
			n++
		}
	}
	return n
}

func hash(s string) []byte { return sha(s) }
