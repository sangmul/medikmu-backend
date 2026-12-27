package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
	"github.com/sangmul/medikmu-backend/internal/maternal/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type fakeStore struct {
	domain.Store
	active   []domain.ActiveRow // ordered by (lmp, id)
	register []domain.AncRegisterRow
	facility string
}

func (f *fakeStore) ActivePregnancies(_ context.Context, facilityID, afterLMP, afterID string, limit int) ([]domain.ActiveRow, error) {
	f.facility = facilityID
	out := []domain.ActiveRow{}
	for _, r := range f.active {
		if afterID != "" && (r.LMP < afterLMP || (r.LMP == afterLMP && r.ID <= afterID)) {
			continue
		}
		out = append(out, r)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) AncRegister(_ context.Context, facilityID, _, _ string) ([]domain.AncRegisterRow, error) {
	f.facility = facilityID
	return f.register, nil
}

const fac = "11111111-1111-1111-1111-111111111111"

func uid(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }

func ptr[T any](v T) *T { return &v }

var now = time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC) // 2026-12-20 10:00 WIB

func newSvc(st *fakeStore) (*service.Service, *audit.Memory) {
	au := &audit.Memory{}
	return service.New(st, nil, au, service.WithClock(func() time.Time { return now })), au
}

func nurse() authctx.Principal {
	return authctx.Principal{UserID: uid(900), FacilityID: fac, Role: "nurse"}
}
func doctor() authctx.Principal {
	return authctx.Principal{UserID: uid(901), FacilityID: fac, Role: "doctor"}
}

func day(offset int) string { return now.AddDate(0, 0, offset).Format("2006-01-02") }

func preg(n, weeks, visits int, last string) domain.ActiveRow {
	p := domain.Pregnancy{ID: uid(n), PatientID: uid(100 + n), PatientName: fmt.Sprintf("Ibu %d", n), LMP: day(-7 * weeks), Status: "active", Gravida: 2, Para: 1, Risks: []string{},
		CreatedAt: now.AddDate(0, 0, -7*weeks+1)}
	return domain.ActiveRow{Pregnancy: p, Visits: visits, LastVisit: last}
}

func TestListActive(t *testing.T) {
	// Ordered by LMP: the furthest along first.
	st := &fakeStore{active: []domain.ActiveRow{
		preg(1, 36, 5, day(-3)),  // week 36: 5 visits, one 3 days ago, but 3 are needed before week 28 -> fine
		preg(2, 30, 2, day(-10)), // week 30 with only 2 visits -> overdue
		preg(3, 20, 2, day(-50)), // week 20, last visit 50 days ago -> overdue
		preg(4, 10, 1, day(-7)),  // fine
		preg(5, 6, 0, ""),        // booked at 6 weeks, no visit yet, booking was ~6 weeks ago -> overdue by gap (booked day(-41)): 41 days, fine
	}}
	svc, au := newSvc(st)
	ctx := context.Background()

	p, err := svc.ListActive(ctx, nurse(), service.ListQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range p.Rows {
		got[r.Pregnancy.PatientName] = r.ANCOverdue
	}
	want := map[string]bool{"Ibu 1": false, "Ibu 2": true, "Ibu 3": true, "Ibu 4": false, "Ibu 5": false}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: anc_overdue = %v, want %v", k, got[k], v)
		}
	}
	if p.Rows[0].Week != 36 || p.Rows[0].Trimester != 3 || p.Rows[0].LastVisit != day(-3) {
		t.Errorf("first row = %+v", p.Rows[0])
	}
	if st.facility != fac {
		t.Errorf("facility %q", st.facility)
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "pregnancy.read" || au.Entries[0].FacilityID != fac {
		t.Errorf("audit = %+v", au.Entries)
	}

	// Only the overdue ones, paged one at a time.
	var names []string
	cursor := ""
	for i := 0; i < 10; i++ {
		pg, err := svc.ListActive(ctx, doctor(), service.ListQuery{OnlyOverdue: true, Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range pg.Rows {
			if !r.ANCOverdue {
				t.Errorf("not overdue: %+v", r)
			}
			names = append(names, r.Pregnancy.PatientName)
		}
		if pg.Next == "" {
			break
		}
		cursor = pg.Next
	}
	if strings.Join(names, ",") != "Ibu 2,Ibu 3" {
		t.Errorf("overdue pages = %v", names)
	}
}

func TestListActiveAcrossStoreBatches(t *testing.T) {
	var rows []domain.ActiveRow
	for i := 1; i <= 230; i++ {
		rows = append(rows, preg(i, 12, 2, day(-5))) // all fine, same LMP: ids order them
	}
	svc, _ := newSvc(&fakeStore{active: rows})
	seen := map[string]bool{}
	cursor := ""
	for {
		p, err := svc.ListActive(context.Background(), nurse(), service.ListQuery{Limit: 100, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Rows {
			if seen[r.Pregnancy.ID] {
				t.Fatalf("duplicate %s", r.Pregnancy.ID)
			}
			seen[r.Pregnancy.ID] = true
		}
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	if len(seen) != 230 {
		t.Errorf("saw %d of 230", len(seen))
	}
}

func TestListActiveRejects(t *testing.T) {
	svc, au := newSvc(&fakeStore{})
	ctx := context.Background()
	for _, who := range []authctx.Principal{{UserID: uid(9), FacilityID: fac, Role: "staff"}, {UserID: uid(9), Role: "doctor"}} {
		if _, err := svc.ListActive(ctx, who, service.ListQuery{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %q: %v", who.Role, err)
		}
	}
	for field, q := range map[string]service.ListQuery{"cursor": {Cursor: "zzz"}, "limit": {Limit: -3}} {
		var ve *domain.ValidationError
		if _, err := svc.ListActive(ctx, nurse(), q); !errors.As(err, &ve) || ve.Fields[field] == "" {
			t.Errorf("%s: %v", field, err)
		}
	}
	au.Err = errors.New("down")
	if _, err := svc.ListActive(ctx, nurse(), service.ListQuery{}); err == nil {
		t.Error("audit failure must fail the read")
	}
}

func TestExportAntenatalRegister(t *testing.T) {
	st := &fakeStore{register: []domain.AncRegisterRow{
		{Date: "2026-12-01", MRN: "RM-1", PatientName: "@evil", BirthDate: "1995-03-02", LMP: "2026-06-01", Gravida: 2, Para: 1, VisitNo: 3, Weeks: 26, WeightKg: ptr(61.5), BPSys: ptr(120), BPDia: ptr(80),
			FHR: ptr(140), Hb: ptr(11.2), Td: true, Risks: []string{"Age over 35", "Anaemia"}},
		{Date: "2026-12-02", MRN: "RM-2", PatientName: "Wati", BirthDate: "2000-01-01", LMP: "2026-09-01", Gravida: 1, Para: 0, VisitNo: 1, Weeks: 13},
	}}
	svc, au := newSvc(st)
	ctx := context.Background()
	b, err := svc.ExportAntenatalRegister(ctx, doctor(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if lines[0] != "Date,MRN,Patient,Birth date,LMP,Due date,Gravida,Para,Visit no,Weeks,Weight kg,BP,LILA cm,Fundal cm,FHR,Hb,Td,Risks" || len(lines) != 3 {
		t.Fatalf("csv = %q", b)
	}
	if lines[1] != "2026-12-01,RM-1,'@evil,1995-03-02,2026-06-01,2027-03-08,2,1,3,26,61.5,120/80,,,140,11.2,Yes,Age over 35; Anaemia" {
		t.Errorf("row 1 = %q", lines[1])
	}
	if lines[2] != "2026-12-02,RM-2,Wati,2000-01-01,2026-09-01,2027-06-08,1,0,1,13,,,,,,,No," {
		t.Errorf("row 2 = %q", lines[2])
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "pregnancy.export.antenatal_register" || au.Entries[0].Metadata["rows"] != 2 || st.facility != fac {
		t.Errorf("audit = %+v facility %q", au.Entries, st.facility)
	}
	cases := []struct {
		name      string
		who       authctx.Principal
		from, to  string
		forbidden bool
		field     string
	}{
		{"nurse", nurse(), "2026-12-01", "2026-12-31", true, ""},
		{"no facility", authctx.Principal{UserID: uid(1), Role: "admin"}, "2026-12-01", "2026-12-31", true, ""},
		{"bad from", doctor(), "x", "2026-12-31", false, "from"},
		{"bad to", doctor(), "2026-12-01", "", false, "to"},
		{"reversed", doctor(), "2026-12-31", "2026-12-01", false, "to"},
		{"over a year", doctor(), "2025-01-01", "2026-12-31", false, "to"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.ExportAntenatalRegister(ctx, c.who, c.from, c.to)
			var ve *domain.ValidationError
			if c.forbidden && !errors.Is(err, domain.ErrForbidden) || c.field != "" && (!errors.As(err, &ve) || ve.Fields[c.field] == "") {
				t.Errorf("err = %v", err)
			}
		})
	}
	if len(au.Entries) != 1 {
		t.Errorf("rejected exports were audited")
	}
}
