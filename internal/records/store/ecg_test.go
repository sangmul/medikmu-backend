package store_test

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

func (f *fixture) ecg(patient, visit string, at time.Time) domain.Ecg {
	return domain.Ecg{PatientID: patient, VisitID: visit, RecordedAt: at, RateBpm: 88, PRMs: 168, QRSMs: 96, QTcMs: 438, Rhythm: "Sinus",
		InvertedTLeads: []string{"V4", "V5", "V6"}, Interpretation: "Sinus rhythm."}
}

func (f *fixture) ecgFile(t *testing.T) string {
	t.Helper()
	var id string
	err := f.pool.QueryRow(t.Context(), `
		INSERT INTO files (owner_user_id, purpose, storage_key, file_name, content_type, size_bytes, sha256, status)
		VALUES ($1, 'medical_document', 'k/' || gen_random_uuid()::text, 'ecg.pdf', 'application/pdf', 1000, repeat('a', 64), 'ready') RETURNING id::text`, f.doc).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestEcgLifecycle(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()

	in := f.ecg(f.patA, f.visit1, t0)
	in.SourceFileID = f.ecgFile(t)
	e, err := f.st.CreateEcg(ctx, f.facA, in, f.doc, t0)
	if err != nil {
		t.Fatal(err)
	}
	if e.ID == "" || e.PatientID != f.patA || e.VisitID != f.visit1 || e.RateBpm != 88 || e.PRMs != 168 || e.QRSMs != 96 || e.QTcMs != 438 || e.Rhythm != "Sinus" ||
		!slices.Equal(e.InvertedTLeads, []string{"V4", "V5", "V6"}) || e.SourceFileID != in.SourceFileID || e.Reviewed() || e.ReviewedBy != nil ||
		e.CreatedBy.ID != f.doc || e.CreatedBy.FullName != "dr. Anindya" || !e.RecordedAt.Equal(t0) || !e.CreatedAt.Equal(t0) {
		t.Fatalf("ecg: %+v", e)
	}
	if _, err := f.st.GetEcg(ctx, f.facB, e.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("facility B reads A's ECG: %v", err)
	}
	if _, err := f.st.GetEcg(ctx, f.facA, "not-a-uuid"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}

	t.Run("without leads, visit or file", func(t *testing.T) {
		in := f.ecg(f.patA, "", t0.Add(-time.Hour))
		in.InvertedTLeads = nil
		got, err := f.st.CreateEcg(ctx, f.facA, in, f.doc, t0)
		if err != nil || got.VisitID != "" || got.SourceFileID != "" || got.InvertedTLeads == nil || len(got.InvertedTLeads) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})

	t.Run("guards", func(t *testing.T) {
		for name, c := range map[string]struct {
			fac string
			in  domain.Ecg
		}{
			"patient of another facility": {f.facA, f.ecg(f.patB, "", t0)},
			"facility B with A's patient": {f.facB, f.ecg(f.patA, "", t0)},
			"visit of another patient":    {f.facA, f.ecg(f.patA, f.visitOtherPatien, t0)},
			"visit of another facility":   {f.facA, f.ecg(f.patA, f.visitB, t0)},
			"file already used":           {f.facA, func() domain.Ecg { x := f.ecg(f.patA, "", t0); x.SourceFileID = in.SourceFileID; return x }()},
			"unknown file": {f.facA, func() domain.Ecg {
				x := f.ecg(f.patA, "", t0)
				x.SourceFileID = "f9999999-0000-4000-8000-000000000000"
				return x
			}()},
		} {
			if _, err := f.st.CreateEcg(ctx, c.fac, c.in, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("database refuses what the service would", func(t *testing.T) {
		for _, q := range []string{
			`UPDATE ecg_recordings SET rate_bpm = 19 WHERE id = $1`, `UPDATE ecg_recordings SET pr_ms = 401 WHERE id = $1`,
			`UPDATE ecg_recordings SET qrs_ms = 39 WHERE id = $1`, `UPDATE ecg_recordings SET qtc_ms = 701 WHERE id = $1`,
			`UPDATE ecg_recordings SET inverted_t_leads = ARRAY['V7'] WHERE id = $1`, `UPDATE ecg_recordings SET rhythm = '' WHERE id = $1`,
			`UPDATE ecg_recordings SET reviewed_by = created_by WHERE id = $1`, // half a review
		} {
			if _, err := f.pool.Exec(ctx, q, e.ID); err == nil {
				t.Errorf("accepted: %s", q)
			}
		}
	})

	t.Run("list: order, paging, isolation", func(t *testing.T) {
		g := f
		var ids []string
		for i := range 5 {
			got, err := g.st.CreateEcg(ctx, g.facA, g.ecg(g.patA2, "", t0.Add(time.Duration(i)*time.Minute)), g.doc, t0)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, got.ID)
		}
		// two recordings at the same instant: ordered by id
		a, _ := g.st.CreateEcg(ctx, g.facA, g.ecg(g.patA2, "", t0), g.doc, t0)
		if _, err := g.st.CreateEcg(ctx, g.facB, g.ecg(g.patB, "", t0), g.doc, t0); err != nil {
			t.Fatal(err)
		}
		var seen []string
		var cur *domain.Cursor
		for {
			rows, err := g.st.ListEcg(ctx, g.facA, g.patA2, cur, 2)
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range rows {
				if i < 2 {
					seen = append(seen, r.ID)
				}
			}
			if len(rows) <= 2 {
				break
			}
			cur = &domain.Cursor{At: rows[1].RecordedAt, ID: rows[1].ID}
		}
		if len(seen) != 6 || seen[0] != ids[4] || seen[3] != ids[1] {
			t.Fatalf("order %v (ids %v, tie %s)", seen, ids, a.ID)
		}
		if rows, _ := g.st.ListEcg(ctx, g.facB, g.patA2, nil, 10); len(rows) != 0 {
			t.Errorf("facility B lists A's patient: %d", len(rows))
		}
		if rows, _ := g.st.ListEcg(ctx, g.facA, g.patB, nil, 10); len(rows) != 0 {
			t.Errorf("A lists B's patient: %d", len(rows))
		}
	})

	t.Run("update keeps the review", func(t *testing.T) {
		got, err := f.st.ReviewEcg(ctx, f.facA, e.ID, f.nurse, t0.Add(time.Hour)) // any user id: the service decides who may
		if err != nil || !got.Reviewed() || got.ReviewedBy.ID != f.nurse || got.ReviewedBy.FullName != "Nurse Dewi" || !got.ReviewedAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("review: %+v %v", got, err)
		}
		upd, err := f.st.UpdateEcgInterpretation(ctx, f.facA, e.ID, "Revised.")
		if err != nil || upd.Interpretation != "Revised." || !upd.Reviewed() || upd.ReviewedBy.ID != f.nurse {
			t.Fatalf("update: %+v %v", upd, err)
		}
		if _, err := f.st.UpdateEcgInterpretation(ctx, f.facB, e.ID, "x"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("facility B updates: %v", err)
		}
		if _, err := f.st.ReviewEcg(ctx, f.facA, e.ID, f.doc, t0); !errors.Is(err, domain.ErrAlreadyReviewed) {
			t.Errorf("second review: %v", err)
		}
		if _, err := f.st.ReviewEcg(ctx, f.facB, e.ID, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("facility B reviews: %v", err)
		}
		if _, err := f.st.ReviewEcg(ctx, f.facA, "e9999999-0000-4000-8000-000000000000", f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("unknown id: %v", err)
		}
	})

	t.Run("discard", func(t *testing.T) {
		in := f.ecg(f.patA, "", t0)
		in.SourceFileID = f.ecgFile(t)
		x, _ := f.st.CreateEcg(ctx, f.facA, in, f.doc, t0)
		if err := f.st.DiscardEcg(ctx, f.facB, x.ID); err != nil { // another facility: nothing happens
			t.Fatal(err)
		}
		if _, err := f.st.GetEcg(ctx, f.facA, x.ID); err != nil {
			t.Fatalf("facility B discarded it: %v", err)
		}
		if err := f.st.DiscardEcg(ctx, f.facA, x.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.GetEcg(ctx, f.facA, x.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("still there: %v", err)
		}
	})
}

// Review is one guarded UPDATE: of many simultaneous reviews exactly one wins. The pool has two connections, so a store
// that kept a connection while asking the pool for another (a transaction around the update plus the re-read) would
// deadlock here.
func TestParallelEcgOnSmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx := t.Context()
	var ids []string
	for i := range 3 {
		e, err := f.st.CreateEcg(ctx, f.facA, f.ecg(f.patA, "", t0.Add(time.Duration(i)*time.Minute)), f.doc, t0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.ID)
	}
	for _, id := range ids {
		const n = 12
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.st.ReviewEcg(ctx, f.facA, id, f.doc, t0.Add(time.Duration(i)*time.Second))
			}()
		}
		wg.Wait()
		wins := 0
		for _, err := range errs {
			switch {
			case err == nil:
				wins++
			case !errors.Is(err, domain.ErrAlreadyReviewed):
				t.Fatalf("unexpected %v", err)
			}
		}
		if wins != 1 {
			t.Fatalf("%d winners for one ECG", wins)
		}
	}
	// creates, reads, updates and specialty appends mixed on the same two connections
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(4)
		go func() {
			defer wg.Done()
			if _, err := f.st.CreateEcg(ctx, f.facA, f.ecg(f.patA, f.visit1, t0.Add(time.Duration(i)*time.Hour)), f.doc, t0); err != nil {
				t.Errorf("create: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := f.st.ListEcg(ctx, f.facA, f.patA, nil, 5); err != nil {
				t.Errorf("list: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := f.st.UpdateEcgInterpretation(ctx, f.facA, ids[0], "x"); err != nil {
				t.Errorf("update: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := f.st.CreateSpecialty(ctx, f.facA, domain.SpecialtyEntry{PatientID: f.patA, Kind: "risk_scores", Data: json.RawMessage(`{"echo_ef_pct":48}`)}, f.doc, t0.Add(time.Duration(i)*time.Second)); err != nil {
				t.Errorf("specialty: %v", err)
			}
		}()
	}
	wg.Wait()
	rows, err := f.st.ListSpecialty(ctx, f.facA, f.patA, domain.SpecialtyFilter{Kind: "risk_scores", Limit: 50})
	if err != nil || len(rows) != 12 {
		t.Fatalf("specialty rows: %d %v", len(rows), err)
	}
}

func TestSpecialtyEntries(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	entry := func(patient, visit, kind, data string) domain.SpecialtyEntry {
		return domain.SpecialtyEntry{PatientID: patient, VisitID: visit, Kind: kind, Data: json.RawMessage(data)}
	}
	a, err := f.st.CreateSpecialty(ctx, f.facA, entry(f.patA, f.visit1, "lesion_map", `{"iga_score": 3}`), f.doc, t0)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if json.Unmarshal(a.Data, &data) != nil || data["iga_score"] != float64(3) || a.ID == "" || a.Kind != "lesion_map" || a.VisitID != f.visit1 || a.PatientID != f.patA ||
		a.CreatedBy.FullName != "dr. Anindya" || !a.CreatedAt.Equal(t0) {
		t.Fatalf("entry: %+v", a)
	}

	t.Run("guards", func(t *testing.T) {
		for name, c := range map[string]struct {
			fac string
			in  domain.SpecialtyEntry
		}{
			"patient of another facility": {f.facA, entry(f.patB, "", "lesion_map", `{}`)},
			"facility B with A's patient": {f.facB, entry(f.patA, "", "lesion_map", `{}`)},
			"visit of another patient":    {f.facA, entry(f.patA, f.visitOtherPatien, "lesion_map", `{}`)},
			"visit of another facility":   {f.facA, entry(f.patA, f.visitB, "lesion_map", `{}`)},
		} {
			if _, err := f.st.CreateSpecialty(ctx, c.fac, c.in, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("list: kind, order, paging, range, isolation", func(t *testing.T) {
		b, _ := f.st.CreateSpecialty(ctx, f.facA, entry(f.patA, "", "lesion_map", `{"iga_score":2}`), f.doc, t0.Add(time.Hour))
		c, _ := f.st.CreateSpecialty(ctx, f.facA, entry(f.patA, "", "lesion_map", `{"iga_score":1}`), f.doc, t0.Add(2*time.Hour))
		if _, err := f.st.CreateSpecialty(ctx, f.facA, entry(f.patA, "", "care_plan", `{"items":[]}`), f.doc, t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
		rows, err := f.st.ListSpecialty(ctx, f.facA, f.patA, domain.SpecialtyFilter{Kind: "lesion_map", Limit: 2})
		if err != nil || len(rows) != 3 || rows[0].ID != c.ID || rows[1].ID != b.ID {
			t.Fatalf("page 1 (limit+1 rows): %+v %v", rows, err)
		}
		rows, _ = f.st.ListSpecialty(ctx, f.facA, f.patA, domain.SpecialtyFilter{Kind: "lesion_map", Limit: 2, Cursor: &domain.Cursor{At: b.CreatedAt, ID: b.ID}})
		if len(rows) != 1 || rows[0].ID != a.ID {
			t.Fatalf("page 2: %+v", rows)
		}
		from, to := t0.Add(30*time.Minute), t0.Add(2*time.Hour)
		rows, _ = f.st.ListSpecialty(ctx, f.facA, f.patA, domain.SpecialtyFilter{Kind: "lesion_map", Limit: 10, From: &from, To: &to})
		if len(rows) != 1 || rows[0].ID != b.ID {
			t.Errorf("range [from, to): %+v", rows)
		}
		if rows, _ := f.st.ListSpecialty(ctx, f.facB, f.patA, domain.SpecialtyFilter{Kind: "lesion_map", Limit: 10}); len(rows) != 0 {
			t.Errorf("facility B lists A's entries: %d", len(rows))
		}
		if rows, _ := f.st.ListSpecialty(ctx, f.facA, f.patA2, domain.SpecialtyFilter{Kind: "lesion_map", Limit: 10}); len(rows) != 0 {
			t.Errorf("another patient's entries: %d", len(rows))
		}
	})
	t.Run("append-only", func(t *testing.T) {
		for _, q := range []string{`UPDATE specialty_entries SET kind = 'x'`, `UPDATE specialty_entries SET data = '{}'`, `DELETE FROM specialty_entries`} {
			if _, err := f.pool.Exec(ctx, q); err == nil {
				t.Errorf("accepted: %s", q)
			}
		}
		var n int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM specialty_entries`).Scan(&n)
		if n != 4 {
			t.Errorf("%d rows", n)
		}
		if _, err := f.pool.Exec(ctx, `INSERT INTO specialty_entries (facility_id, patient_id, kind, data, created_by) VALUES ($1, $2, 'x', '[]', $3)`, f.facA, f.patA, f.doc); err == nil {
			t.Error("a non-object data was accepted")
		}
	})
}
