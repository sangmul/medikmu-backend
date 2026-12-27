package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/immunization/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// fakeStore implements only what the list and export use; the rest panics through the nil embedded interface.
type fakeStore struct {
	domain.Store
	children []domain.Candidate // sorted by SortKey, id
	register []domain.RegisterRow
	facility string
	calls    int
}

func (f *fakeStore) Children(_ context.Context, facilityID, _, afterName, afterID string, limit int) ([]domain.Candidate, error) {
	f.calls++
	f.facility = facilityID
	out := []domain.Candidate{}
	for _, c := range f.children {
		if afterID != "" && (c.SortKey < afterName || (c.SortKey == afterName && c.PatientID < afterID)) {
			continue
		}
		out = append(out, c)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) Register(_ context.Context, facilityID, _, _ string) ([]domain.RegisterRow, error) {
	f.facility = facilityID
	return f.register, nil
}

const fac = "11111111-1111-1111-1111-111111111111"

func uid(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }

func newSvc(st *fakeStore) (*service.Service, *audit.Memory) {
	au := &audit.Memory{}
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC) // 10:00 WIB
	return service.New(st, nil, au, service.WithClock(func() time.Time { return now })), au
}

func nurse() authctx.Principal {
	return authctx.Principal{UserID: uid(900), FacilityID: fac, Role: "nurse"}
}
func doctor() authctx.Principal {
	return authctx.Principal{UserID: uid(901), FacilityID: fac, Role: "doctor"}
}

// children: born 2026-10-20 (2 months: hb0, bcg, polio1 overdue/due? see below), plus an infant of 11 months and a 5-year-old.
func children() []domain.Candidate {
	return []domain.Candidate{
		{PatientID: uid(1), Name: "Ayu", SortKey: "ayu", BirthDate: "2026-10-20"},     // 2 months old: hb0 (due 10-20) overdue since 3 months not reached, bcg+polio1 due 11-20, dpt1 due 12-20
		{PatientID: uid(2), Name: "Budi", SortKey: "budi", BirthDate: "2024-01-01"},   // 35 months: too old for the list
		{PatientID: uid(3), Name: "Citra", SortKey: "citra", BirthDate: "2026-01-20"}, // 11 months
	}
}

func TestDueList(t *testing.T) {
	st := &fakeStore{children: children()}
	svc, au := newSvc(st)
	ctx := context.Background()

	page, err := svc.DueList(ctx, nurse(), service.DueQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Rows {
		if r.PatientID == uid(2) {
			t.Errorf("a 35-month-old child is listed: %+v", r)
		}
		if r.State != "due" && r.State != "overdue" {
			t.Errorf("state %q listed", r.State)
		}
		if r.DaysOverdue < 0 {
			t.Errorf("negative days: %+v", r)
		}
	}
	if len(page.Rows) == 0 || page.Rows[0].PatientName != "Ayu" {
		t.Fatalf("rows = %+v", page.Rows)
	}
	if st.facility != fac {
		t.Errorf("store asked for facility %q", st.facility)
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "immunization.read" || au.Entries[0].FacilityID != fac {
		t.Errorf("audit = %+v", au.Entries)
	}

	// Filters.
	cases := []struct {
		name  string
		q     service.DueQuery
		check func(service.DueRow) bool
	}{
		{"overdue only", service.DueQuery{Status: "overdue"}, func(r service.DueRow) bool { return r.State == "overdue" }},
		{"due only", service.DueQuery{Status: "due"}, func(r service.DueRow) bool { return r.State == "due" }},
		{"by code", service.DueQuery{Vaccine: "MR1"}, func(r service.DueRow) bool { return r.Code == "mr1" }},
		{"by vaccine name", service.DueQuery{Vaccine: "dpt-hb-hib"}, func(r service.DueRow) bool { return r.Vaccine == "DPT-HB-Hib" }},
		{"before", service.DueQuery{Before: "2026-11-01"}, func(r service.DueRow) bool { return r.DueOn < "2026-11-01" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.q.Limit = 100
			p, err := svc.DueList(ctx, doctor(), c.q)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Rows) == 0 {
				t.Fatal("no rows")
			}
			for _, r := range p.Rows {
				if !c.check(r) {
					t.Errorf("row does not match: %+v", r)
				}
			}
		})
	}

	// A given dose leaves the list.
	given := children()
	given[0].Records = []domain.Record{{PatientID: uid(1), Code: "hb0", Date: "2026-10-21"}}
	svc2, _ := newSvc(&fakeStore{children: given})
	p, _ := svc2.DueList(ctx, nurse(), service.DueQuery{Limit: 100})
	for _, r := range p.Rows {
		if r.PatientID == uid(1) && r.Code == "hb0" {
			t.Errorf("given dose still listed: %+v", r)
		}
	}
}

func TestDueListCursorWalksEveryRowOnce(t *testing.T) {
	st := &fakeStore{children: children()}
	svc, _ := newSvc(st)
	all, err := svc.DueList(context.Background(), nurse(), service.DueQuery{Limit: 100})
	if err != nil || all.Next != "" {
		t.Fatalf("all: %v next %q", err, all.Next)
	}
	var got []string
	cursor := ""
	for pages := 0; pages < 50; pages++ {
		p, err := svc.DueList(context.Background(), nurse(), service.DueQuery{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Rows) > 2 {
			t.Fatalf("page of %d", len(p.Rows))
		}
		for _, r := range p.Rows {
			got = append(got, r.PatientID+r.Code)
		}
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	var want []string
	for _, r := range all.Rows {
		want = append(want, r.PatientID+r.Code)
	}
	if !slices.Equal(got, want) {
		t.Errorf("paged rows %v, want %v", got, want)
	}
}

func TestDueListCursorAcrossStoreBatches(t *testing.T) {
	var many []domain.Candidate
	for i := 1; i <= 250; i++ {
		many = append(many, domain.Candidate{PatientID: uid(i), Name: fmt.Sprintf("n%03d", i), SortKey: fmt.Sprintf("n%03d", i), BirthDate: "2026-10-20"})
	}
	svc, _ := newSvc(&fakeStore{children: many})
	p, err := svc.DueList(context.Background(), nurse(), service.DueQuery{Limit: 100, Status: "overdue", Vaccine: "hb0"})
	if err != nil {
		t.Fatal(err)
	}
	// hb0 fell due on the birth date and is overdue only after 3 months, so none is overdue; due ones come from every batch.
	if len(p.Rows) != 0 {
		t.Fatalf("overdue rows %d", len(p.Rows))
	}
	seen := map[string]bool{}
	cursor := ""
	for {
		pg, err := svc.DueList(context.Background(), nurse(), service.DueQuery{Limit: 100, Vaccine: "hb0", Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range pg.Rows {
			if seen[r.PatientID] {
				t.Fatalf("duplicate %s", r.PatientID)
			}
			seen[r.PatientID] = true
		}
		if pg.Next == "" {
			break
		}
		cursor = pg.Next
	}
	if len(seen) != 250 {
		t.Errorf("saw %d of 250 children", len(seen))
	}
}

func TestDueListRejects(t *testing.T) {
	svc, au := newSvc(&fakeStore{children: children()})
	ctx := context.Background()
	for _, who := range []authctx.Principal{{UserID: uid(9), FacilityID: fac, Role: "staff"}, {UserID: uid(9), Role: "doctor"}, {UserID: uid(9)}} {
		if _, err := svc.DueList(ctx, who, service.DueQuery{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %q: err = %v", who.Role, err)
		}
	}
	for field, q := range map[string]service.DueQuery{
		"status": {Status: "upcoming"}, "vaccine": {Vaccine: "polio-x"}, "before": {Before: "yesterday"}, "cursor": {Cursor: "!!"}, "limit": {Limit: -1},
	} {
		_, err := svc.DueList(ctx, nurse(), q)
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || ve.Fields[field] == "" {
			t.Errorf("%s: err = %v", field, err)
		}
	}
	if len(au.Entries) != 0 {
		t.Errorf("rejected calls were audited: %+v", au.Entries)
	}
	au.Err = errors.New("down")
	if _, err := svc.DueList(ctx, nurse(), service.DueQuery{}); err == nil {
		t.Error("audit failure must fail the read")
	}
}

func TestExportRegister(t *testing.T) {
	rows := []domain.RegisterRow{
		{Record: domain.Record{Date: "2026-12-01", Code: "mr1", BatchNo: "B1", Expiry: "2027-12-01", Site: "Left thigh", Vaccinator: "Bidan Sari", Reaction: &domain.Reaction{Severity: "Mild"}},
			MRN: "RM-1", PatientName: "=HYPERLINK(\"x\")", BirthDate: "2026-01-02", Sex: "F"},
		{Record: domain.Record{Date: "2026-12-02", Code: "custom", Custom: "Rabies", BatchNo: "B2", Expiry: "2027-12-01", Site: "Oral", Vaccinator: "dr. A"}, MRN: "RM-2", PatientName: "Dewi", BirthDate: "2025-01-02", Sex: "M"},
	}
	st := &fakeStore{register: rows}
	svc, au := newSvc(st)
	ctx := context.Background()
	b, err := svc.ExportRegister(ctx, doctor(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if lines[0] != "Date,MRN,Patient,Birth date,Sex,Vaccine,Dose,Batch no,Expiry,Site,Vaccinator,Reaction" || len(lines) != 3 {
		t.Fatalf("csv = %q", b)
	}
	if !strings.Contains(lines[1], `"'=HYPERLINK(""x"")"`) || !strings.Contains(lines[1], "Measles-rubella (MR)") || !strings.HasSuffix(lines[1], "Mild") {
		t.Errorf("row 1 = %q", lines[1])
	}
	if !strings.Contains(lines[2], "Rabies,Custom") {
		t.Errorf("row 2 = %q", lines[2])
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "immunization.export.register" || au.Entries[0].Metadata["rows"] != 2 {
		t.Errorf("audit = %+v", au.Entries)
	}
	if st.facility != fac {
		t.Errorf("facility %q", st.facility)
	}

	bad := []struct {
		name         string
		who          authctx.Principal
		from, to     string
		forbidden    bool
		invalidField string
	}{
		{"nurse", nurse(), "2026-12-01", "2026-12-31", true, ""},
		{"no facility", authctx.Principal{UserID: uid(1), Role: "doctor"}, "2026-12-01", "2026-12-31", true, ""},
		{"bad from", doctor(), "01-12-2026", "2026-12-31", false, "from"},
		{"bad to", doctor(), "2026-12-01", "", false, "to"},
		{"reversed", doctor(), "2026-12-31", "2026-12-01", false, "to"},
		{"over a year", doctor(), "2025-01-01", "2026-12-31", false, "to"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.ExportRegister(ctx, c.who, c.from, c.to)
			var ve *domain.ValidationError
			switch {
			case c.forbidden && !errors.Is(err, domain.ErrForbidden):
				t.Errorf("err = %v", err)
			case c.invalidField != "" && (!errors.As(err, &ve) || ve.Fields[c.invalidField] == ""):
				t.Errorf("err = %v", err)
			}
		})
	}
	if len(au.Entries) != 1 {
		t.Errorf("rejected exports were audited: %d entries", len(au.Entries))
	}
}
