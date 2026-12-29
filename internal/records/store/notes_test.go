package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var t0 = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC) // 10:00 WIB

func (f *fixture) newRecord(t *testing.T, visit string, sections map[string]string) domain.Record {
	t.Helper()
	patient := f.patA
	r, err := f.st.CreateRecord(t.Context(), f.facA, domain.NoteInput{PatientID: patient, VisitID: visit, DoctorID: f.doc, Specialty: "pediatrics", Sections: sections}, t0)
	if err != nil {
		t.Fatalf("create record: %v", err)
	}
	return r
}

func (f *fixture) secondDoctor(t *testing.T) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO users (email, password_hash, full_name) VALUES ('dok2@a.test', 'x', 'dr. Budi') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRecordLifecycle(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	r := f.newRecord(t, f.visit1, map[string]string{"s": "no fever", "o": "alert"})
	if r.Status != "draft" || r.Version != 1 || r.Doctor.FullName != "dr. Anindya" || r.Sections["s"] != "no fever" || r.VisitID != f.visit1 || r.SignedAt != nil || len(r.Addenda) != 0 {
		t.Fatalf("created: %+v", r)
	}

	t.Run("one record per visit, also under a race", func(t *testing.T) {
		_, err := f.st.CreateRecord(ctx, f.facA, domain.NoteInput{PatientID: f.patA, VisitID: f.visit1, DoctorID: f.doc, Specialty: "pediatrics"}, t0)
		var ex *domain.RecordExistsError
		if !errors.As(err, &ex) || ex.RecordID != r.ID {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("guards", func(t *testing.T) {
		for name, in := range map[string]struct {
			fac string
			in  domain.NoteInput
		}{
			"visit of another patient":    {f.facA, domain.NoteInput{PatientID: f.patA2, VisitID: f.visit2}},
			"patient of another facility": {f.facA, domain.NoteInput{PatientID: f.patB}},
			"visit of another facility":   {f.facA, domain.NoteInput{PatientID: f.patA, VisitID: f.visitB}},
			"facility B with A's patient": {f.facB, domain.NoteInput{PatientID: f.patA}},
			"not a uuid":                  {f.facA, domain.NoteInput{PatientID: "x"}},
		} {
			in.in.DoctorID, in.in.Specialty = f.doc, "pediatrics"
			if _, err := f.st.CreateRecord(ctx, in.fac, in.in, t0); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	// patch: merge, clear, version lock
	p, err := f.st.PatchRecord(ctx, f.facA, r.ID, 1, map[string]string{"p": "vaccine"}, []string{"o"}, f.doc, t0.Add(time.Minute))
	if err != nil || p.Version != 2 || p.Sections["p"] != "vaccine" || p.Sections["s"] != "no fever" || len(p.Sections) != 2 || !p.UpdatedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("patch: %+v %v", p, err)
	}
	var vc *domain.VersionConflictError
	if _, err := f.st.PatchRecord(ctx, f.facA, r.ID, 1, map[string]string{"p": "x"}, nil, f.doc, t0); !errors.As(err, &vc) || vc.Current != 2 {
		t.Fatalf("stale patch: %v", err)
	}
	if _, err := f.st.PatchRecord(ctx, f.facA, r.ID, 2, nil, nil, f.doc, t0); err != nil {
		t.Fatalf("empty patch: %v", err)
	}

	// addendum on a draft
	if _, err := f.st.AddAddendum(ctx, f.facA, r.ID, "early", f.doc, t0); !errors.Is(err, domain.ErrRecordNotSigned) {
		t.Fatalf("addendum on draft: %v", err)
	}

	// sign
	s, err := f.st.SignRecord(ctx, f.facA, r.ID, 3, f.doc, t0.Add(time.Hour))
	if err != nil || s.Status != "signed" || s.Version != 4 || s.SignedAt == nil || !s.SignedAt.Equal(t0.Add(time.Hour)) || s.SignedBy == nil || s.SignedBy.FullName != "dr. Anindya" {
		t.Fatalf("sign: %+v %v", s, err)
	}
	if _, err := f.st.SignRecord(ctx, f.facA, r.ID, 3, f.doc, t0); !errors.Is(err, domain.ErrRecordSigned) {
		t.Fatalf("sign twice: %v", err)
	}
	if _, err := f.st.PatchRecord(ctx, f.facA, r.ID, 4, map[string]string{"s": "changed"}, nil, f.doc, t0); !errors.Is(err, domain.ErrRecordSigned) {
		t.Fatalf("patch signed: %v", err)
	}
	var revs int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM encounter_revisions WHERE encounter_id = $1 AND version = 4 AND sections->>'s' = 'no fever'`, r.ID).Scan(&revs); err != nil || revs != 1 {
		t.Fatalf("revision of the signed state: %d %v", revs, err)
	}

	// addenda: append-only, in order, after signing
	d2 := f.secondDoctor(t)
	a1, err := f.st.AddAddendum(ctx, f.facA, r.ID, "Parent called.", f.doc, t0.Add(2*time.Hour))
	if err != nil || a1.AddedBy.FullName != "dr. Anindya" || a1.Text != "Parent called." {
		t.Fatalf("addendum: %+v %v", a1, err)
	}
	if _, err := f.st.AddAddendum(ctx, f.facA, r.ID, "Second.", d2, t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _ := f.st.GetRecord(ctx, f.facA, r.ID)
	if len(got.Addenda) != 2 || got.Addenda[0].ID != a1.ID || got.Addenda[1].AddedBy.FullName != "dr. Budi" || got.Version != 4 {
		t.Fatalf("record with addenda: %+v", got)
	}

	t.Run("the database refuses changes to signed and append-only rows", func(t *testing.T) {
		for name, q := range map[string]string{
			"update signed sections": `UPDATE encounters SET sections = '{}' WHERE id = $1`,
			"update signed version":  `UPDATE encounters SET version = 1 WHERE id = $1`,
			"delete signed":          `DELETE FROM encounters WHERE id = $1`,
			"update addendum":        `UPDATE encounter_addenda SET text = 'x' WHERE encounter_id = $1`,
			"delete addendum":        `DELETE FROM encounter_addenda WHERE encounter_id = $1`,
			"update revision":        `UPDATE encounter_revisions SET sections = '{}' WHERE encounter_id = $1`,
			"delete revision":        `DELETE FROM encounter_revisions WHERE encounter_id = $1`,
		} {
			if _, err := f.pool.Exec(ctx, q, r.ID); err == nil {
				t.Errorf("%s was allowed", name)
			}
		}
	})
}

func TestRevisionEveryTenthVersion(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	r := f.newRecord(t, f.visit1, map[string]string{"s": "0"})
	for v := 1; v < 21; v++ {
		if _, err := f.st.PatchRecord(ctx, f.facA, r.ID, v, map[string]string{"s": fmt.Sprint(v)}, nil, f.doc, t0); err != nil {
			t.Fatal(err)
		}
	}
	var versions string
	if err := f.pool.QueryRow(ctx, `SELECT string_agg(version::text || ':' || (sections->>'s'), ',' ORDER BY version) FROM encounter_revisions WHERE encounter_id = $1`, r.ID).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != "10:9,20:19" {
		t.Fatalf("revisions: %q", versions)
	}
}

func TestRecordFacilityIsolation(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	r := f.newRecord(t, f.visit1, map[string]string{"s": "a"})
	s := f.newRecord(t, f.visit2, map[string]string{"s": "b"})
	if _, err := f.st.SignRecord(ctx, f.facA, s.ID, 1, f.doc, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.GetRecord(ctx, f.facB, r.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := f.st.PatchRecord(ctx, f.facB, r.ID, 1, map[string]string{"s": "x"}, nil, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("patch: %v", err)
	}
	if _, err := f.st.SignRecord(ctx, f.facB, r.ID, 1, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("sign: %v", err)
	}
	if _, err := f.st.AddAddendum(ctx, f.facB, s.ID, "x", f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("addendum: %v", err)
	}
	if rows, _ := f.st.ListRecords(ctx, f.facB, f.patA, domain.RecordFilter{Limit: 10}); len(rows) != 0 {
		t.Errorf("list: %v", rows)
	}
	if c, _ := f.st.CountDrafts(ctx, f.facB, f.doc, t0); c.Drafts != 0 {
		t.Errorf("drafts: %+v", c)
	}
	if ok, _ := f.st.ClaimUpdateAudit(ctx, f.facB, r.ID, t0); ok {
		t.Error("audit claim across facilities")
	}
	got, _ := f.st.GetRecord(ctx, f.facA, r.ID)
	if got.Version != 1 || got.Sections["s"] != "a" {
		t.Errorf("record changed by the other facility: %+v", got)
	}
}

func TestListRecordsAndDrafts(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	// visit1 09:00 WIB 1 Dec (visit date 2026-12-01). A primary diagnosis on it. visit2 is an hour later.
	r1 := f.newRecord(t, f.visit1, map[string]string{"s": "Cough for two days\nmore", "p": "rest"})
	if _, err := f.st.CreateDiagnosis(ctx, f.facA, domain.Diagnosis{PatientID: f.patA, VisitID: f.visit1, Code: "", Title: "Common cold", Kind: "primary", Status: "active", Since: "2026-12-01", AddedBy: domain.Person{ID: f.doc}}); err != nil {
		t.Fatal(err)
	}
	r2, err := f.st.CreateRecord(ctx, f.facA, domain.NoteInput{PatientID: f.patA, VisitID: f.visit2, DoctorID: f.doc, Specialty: "general_practice", Sections: map[string]string{"cc": strings.Repeat("x", 300)}}, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// a visit-less note created at 18:00 UTC = 01:00 WIB on 2 Dec: its day is the facility-local 2026-12-02
	r3, err := f.st.CreateRecord(ctx, f.facA, domain.NoteInput{PatientID: f.patA, DoctorID: f.doc, Specialty: "pediatrics", Sections: map[string]string{"s": "phone"}}, time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SignRecord(ctx, f.facA, r2.ID, 1, f.doc, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := f.st.ListRecords(ctx, f.facA, f.patA, domain.RecordFilter{Limit: 10})
	if err != nil || len(rows) != 3 {
		t.Fatalf("%v %v", rows, err)
	}
	if rows[0].ID != r3.ID || rows[1].ID != r2.ID || rows[2].ID != r1.ID {
		t.Fatalf("order: %v %v %v", rows[0].ID, rows[1].ID, rows[2].ID)
	}
	if rows[0].Date != "2026-12-02" || rows[0].VisitID != "" || rows[0].Chief != "phone" {
		t.Errorf("visit-less row: %+v", rows[0])
	}
	if rows[1].Date != "2026-12-01" || rows[1].Status != "signed" || len(rows[1].Chief) != 300 && len(rows[1].Chief) != 500 || rows[1].PrimaryDiagnosis != nil {
		t.Errorf("signed row: %+v", rows[1])
	}
	if rows[2].PrimaryDiagnosis == nil || rows[2].PrimaryDiagnosis.Title != "Common cold" || rows[2].Chief != "Cough for two days\nmore" || rows[2].Doctor.FullName != "dr. Anindya" {
		t.Errorf("row with diagnosis: %+v", rows[2])
	}

	for name, tt := range map[string]struct {
		f    domain.RecordFilter
		want []string
	}{
		"status draft":  {domain.RecordFilter{Status: "draft", Limit: 10}, []string{r3.ID, r1.ID}},
		"status signed": {domain.RecordFilter{Status: "signed", Limit: 10}, []string{r2.ID}},
		"from":          {domain.RecordFilter{From: "2026-12-02", Limit: 10}, []string{r3.ID}},
		"to":            {domain.RecordFilter{To: "2026-12-01", Limit: 10}, []string{r2.ID, r1.ID}},
		"range":         {domain.RecordFilter{From: "2026-12-01", To: "2026-12-01", Limit: 10}, []string{r2.ID, r1.ID}},
	} {
		got, err := f.st.ListRecords(ctx, f.facA, f.patA, tt.f)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range got {
			ids = append(ids, r.ID)
		}
		if fmt.Sprint(ids) != fmt.Sprint(tt.want) {
			t.Errorf("%s: %v, want %v", name, ids, tt.want)
		}
	}
	// keyset paging: limit+1 rows, cursor continues
	page, _ := f.st.ListRecords(ctx, f.facA, f.patA, domain.RecordFilter{Limit: 1})
	if len(page) != 2 {
		t.Fatalf("limit+1: %d", len(page))
	}
	next, _ := f.st.ListRecords(ctx, f.facA, f.patA, domain.RecordFilter{Limit: 5, Cursor: &domain.Cursor{At: page[0].CreatedAt, ID: page[0].ID}})
	if len(next) != 2 || next[0].ID != r2.ID {
		t.Errorf("after cursor: %v", next)
	}
	if rows, _ := f.st.ListRecords(ctx, f.facA, f.patA2, domain.RecordFilter{Limit: 5}); len(rows) != 0 {
		t.Errorf("other patient: %v", rows)
	}

	// drafts: r1 (1 Dec 03:00 UTC) and r3 (1 Dec 18:00 UTC = 2 Dec local). "now" is 2 Dec 02:00 WIB (1 Dec 19:00 UTC).
	c, err := f.st.CountDrafts(ctx, f.facA, f.doc, time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC))
	if err != nil || c.Drafts != 2 || c.OlderThanToday != 1 {
		t.Fatalf("drafts: %+v %v", c, err)
	}
	if c, _ := f.st.CountDrafts(ctx, f.facA, f.nurse, t0); c.Drafts != 0 {
		t.Errorf("other doctor: %+v", c)
	}
}

func TestClaimUpdateAuditThrottle(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	r := f.newRecord(t, f.visit1, nil)
	claim := func(at time.Time) bool {
		ok, err := f.st.ClaimUpdateAudit(ctx, f.facA, r.ID, at)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !claim(t0) || claim(t0.Add(30*time.Second)) || !claim(t0.Add(61*time.Second)) || claim(t0.Add(90*time.Second)) {
		t.Fatal("throttle")
	}
	if _, err := f.st.SignRecord(ctx, f.facA, r.ID, 1, f.doc, t0); err != nil {
		t.Fatal(err)
	}
	if claim(t0.Add(time.Hour)) {
		t.Error("claim on a signed record")
	}
}

// Pools with two connections: a transaction that also asked the pool for a connection (the deadlock CI's four-connection
// pools would hit) hangs here. Patches, signs, addenda and creates run in parallel.
func TestParallelNoteWritesOnSmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Run("two tabs patch the same version: one wins", func(t *testing.T) {
		r := f.newRecord(t, f.visit1, map[string]string{"s": "a"})
		const n = 16
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.st.PatchRecord(ctx, f.facA, r.ID, 1, map[string]string{"s": fmt.Sprint(i)}, nil, f.doc, t0)
			}()
		}
		wg.Wait()
		wins := 0
		for _, err := range errs {
			var vc *domain.VersionConflictError
			switch {
			case err == nil:
				wins++
			case !errors.As(err, &vc):
				t.Fatalf("unexpected: %v", err)
			}
		}
		got, _ := f.st.GetRecord(ctx, f.facA, r.ID)
		if wins != 1 || got.Version != 2 {
			t.Fatalf("wins=%d version=%d", wins, got.Version)
		}
	})

	t.Run("sign racing patches: signed state is whatever was committed, nothing changes after", func(t *testing.T) {
		r := f.newRecord(t, f.visit2, map[string]string{"s": "a"})
		const n = 10
		var wg sync.WaitGroup
		signErrs := make([]error, n)
		for i := range n {
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, signErrs[i] = f.st.SignRecord(ctx, f.facA, r.ID, 1, f.doc, t0)
			}()
			go func() {
				defer wg.Done()
				_, _ = f.st.PatchRecord(ctx, f.facA, r.ID, 1, map[string]string{"s": fmt.Sprint(i)}, nil, f.doc, t0)
			}()
		}
		wg.Wait()
		signs := 0
		for _, err := range signErrs {
			if err == nil {
				signs++
			}
		}
		got, _ := f.st.GetRecord(ctx, f.facA, r.ID)
		// Both writes carry version 1, so exactly one of all 2n requests wins.
		if got.Version != 2 || (got.Status == "signed") != (signs == 1) {
			t.Fatalf("signs=%d record=%+v", signs, got)
		}
		var revs int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM encounter_revisions WHERE encounter_id = $1`, r.ID).Scan(&revs); err != nil {
			t.Fatal(err)
		}
		if want := signs; revs != want {
			t.Errorf("revisions %d, want %d", revs, want)
		}
	})

	t.Run("creates for one visit: one wins, the rest see it", func(t *testing.T) {
		const n = 12
		var wg sync.WaitGroup
		errs := make([]error, n)
		ids := make([]string, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var r domain.Record
				r, errs[i] = f.st.CreateRecord(ctx, f.facA, domain.NoteInput{PatientID: f.patA2, VisitID: f.visitOtherPatien, DoctorID: f.doc, Specialty: "pediatrics"}, t0)
				ids[i] = r.ID
			}()
		}
		wg.Wait()
		created, existing := 0, 0
		winner := ""
		for i, err := range errs {
			var ex *domain.RecordExistsError
			switch {
			case err == nil:
				created++
				winner = ids[i]
			case errors.As(err, &ex):
				existing++
			default:
				t.Fatalf("unexpected: %v", err)
			}
		}
		if created != 1 || existing != n-1 {
			t.Fatalf("created=%d existing=%d (%v)", created, existing, winner)
		}
	})

	t.Run("addenda in parallel", func(t *testing.T) {
		r := f.newRecord(t, f.visit1Alt(t), map[string]string{"s": "a"})
		if _, err := f.st.SignRecord(ctx, f.facA, r.ID, 1, f.doc, t0); err != nil {
			t.Fatal(err)
		}
		const n = 12
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.st.AddAddendum(ctx, f.facA, r.ID, fmt.Sprint("note ", i), f.doc, t0)
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := f.st.GetRecord(ctx, f.facA, r.ID); len(got.Addenda) != n {
			t.Errorf("addenda: %d", len(got.Addenda))
		}
	})
}

// visit1Alt adds one more visit of patient A (the fixture's own two are used by other subtests).
func (f *fixture) visit1Alt(t *testing.T) string {
	t.Helper()
	var id string
	err := f.pool.QueryRow(t.Context(), `
		INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status)
		VALUES ($1, $2, $3, $4, 30, 'in_room') RETURNING id::text`, f.facA, f.doc, f.patA, t0.Add(48*time.Hour)).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
