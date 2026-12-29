package store_test

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

func (f *fixture) saveChart(t *testing.T, patient string, base int, visit string, at time.Time, teeth map[string]domain.Tooth) (domain.Odontogram, error) {
	t.Helper()
	return f.st.SaveOdontogram(t.Context(), f.facA, domain.OdontogramSave{PatientID: patient, BaseRevision: base, VisitID: visit, Teeth: teeth,
		Changed: domain.ChangedTeeth(nil, teeth), ActorID: f.doc, At: at})
}

func TestOdontogramRevisions(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()

	empty, err := f.st.CurrentOdontogram(ctx, f.facA, f.patA)
	if err != nil || empty.Revision != 0 || len(empty.Teeth) != 0 || empty.UpdatedAt != nil || empty.UpdatedBy != nil {
		t.Fatalf("empty: %+v %v", empty, err)
	}

	first, err := f.saveChart(t, f.patA, 0, f.visit1, t0, map[string]domain.Tooth{"18": {Condition: "missing", Note: "Extracted 2019"}, "24": {Condition: "cavity"}})
	if err != nil || first.Revision != 1 || len(first.Teeth) != 2 || first.Teeth["18"].Note != "Extracted 2019" || first.UpdatedBy.FullName != "dr. Anindya" || !first.UpdatedAt.Equal(t0) {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := f.saveChart(t, f.patA, 1, "", t0.Add(time.Hour), map[string]domain.Tooth{"18": {Condition: "missing", Note: "Extracted 2019"}, "24": {Condition: "filling"}})
	if err != nil || second.Revision != 2 || second.Teeth["24"].Condition != "filling" {
		t.Fatalf("second: %+v %v", second, err)
	}
	cur, _ := f.st.CurrentOdontogram(ctx, f.facA, f.patA)
	if cur.Revision != 2 || cur.Teeth["24"].Condition != "filling" {
		t.Fatalf("current: %+v", cur)
	}

	t.Run("a stale or future base is a conflict with the current revision", func(t *testing.T) {
		for _, base := range []int{0, 1, 3} {
			_, err := f.saveChart(t, f.patA, base, "", t0, nil)
			var rc *domain.RevisionConflictError
			if !errors.As(err, &rc) || rc.Current != 2 {
				t.Errorf("base %d: %v", base, err)
			}
		}
	})
	t.Run("guards", func(t *testing.T) {
		if _, err := f.saveChart(t, f.patB, 0, "", t0, nil); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("patient of another facility: %v", err)
		}
		if _, err := f.saveChart(t, f.patA2, 0, f.visit1, t0, nil); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("visit of another patient: %v", err)
		}
		if _, err := f.saveChart(t, f.patA2, 0, f.visitB, t0, nil); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("visit of another facility: %v", err)
		}
		if _, err := f.saveChart(t, "x", 0, "", t0, nil); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("not a uuid: %v", err)
		}
		if _, err := f.st.SaveOdontogram(ctx, f.facB, domain.OdontogramSave{PatientID: f.patA, BaseRevision: 2, ActorID: f.doc, At: t0}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("facility B saving A's patient: %v", err)
		}
		if got, _ := f.st.CurrentOdontogram(ctx, f.facB, f.patA); got.Revision != 0 || len(got.Teeth) != 0 {
			t.Errorf("facility B sees A's chart: %+v", got)
		}
		if got, _ := f.st.CurrentOdontogram(ctx, f.facA, f.patA2); got.Revision != 0 {
			t.Errorf("another patient's chart moved: %+v", got)
		}
	})

	t.Run("history: newest first, paged, scoped", func(t *testing.T) {
		all, err := f.st.ListOdontogramRevisions(ctx, f.facA, f.patA, nil, 10)
		if err != nil || len(all) != 2 || all[0].Revision != 2 || all[1].Revision != 1 || all[1].VisitID != f.visit1 || all[0].VisitID != "" ||
			!slices.Equal(all[1].ChangedTeeth, []string{"18", "24"}) || all[0].SavedBy.FullName != "dr. Anindya" {
			t.Fatalf("%+v %v", all, err)
		}
		one, _ := f.st.ListOdontogramRevisions(ctx, f.facA, f.patA, nil, 1)
		if len(one) != 2 {
			t.Fatalf("limit+1 rows expected: %+v", one)
		}
		rest, _ := f.st.ListOdontogramRevisions(ctx, f.facA, f.patA, &domain.Cursor{ID: one[0].ID}, 10)
		if len(rest) != 1 || rest[0].Revision != 1 {
			t.Fatalf("after cursor: %+v", rest)
		}
		if other, _ := f.st.ListOdontogramRevisions(ctx, f.facB, f.patA, nil, 10); len(other) != 0 {
			t.Errorf("facility B lists A's history: %+v", other)
		}
		if bad, _ := f.st.ListOdontogramRevisions(ctx, f.facB, f.patA, &domain.Cursor{ID: one[0].ID}, 10); len(bad) != 0 {
			t.Errorf("a cursor of another facility's row: %+v", bad)
		}
	})

	t.Run("the history is append-only in the database", func(t *testing.T) {
		for name, q := range map[string]string{
			"update": `UPDATE odontogram_revisions SET teeth = '{}'::jsonb`,
			"delete": `DELETE FROM odontogram_revisions`,
		} {
			if _, err := f.pool.Exec(ctx, q); err == nil {
				t.Errorf("%s was accepted", name)
			}
		}
		var n int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM odontogram_revisions`).Scan(&n)
		if n != 2 {
			t.Errorf("%d rows after attempts to change history", n)
		}
		// the same revision number twice is refused by the unique constraint
		if _, err := f.pool.Exec(ctx, `INSERT INTO odontogram_revisions (facility_id, patient_id, revision, teeth, saved_at) VALUES ($1, $2, 2, '{}', now())`, f.facA, f.patA); err == nil {
			t.Error("duplicate revision accepted")
		}
	})
}

// Two connections only. The save is one statement, no transaction: two tabs saving the same base revision at once
// give exactly one winner, the other gets a conflict (never a 500, never a hang), and revisions stay gapless.
func TestParallelOdontogramSavesOnSmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx := t.Context()
	var wg sync.WaitGroup
	for round := 0; round < 3; round++ {
		const n = 12
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.saveChart(t, f.patA, round, "", t0, map[string]domain.Tooth{"24": {Condition: "cavity", Note: string(rune('a' + i))}})
			}()
		}
		wg.Wait()
		wins := 0
		for _, err := range errs {
			var rc *domain.RevisionConflictError
			switch {
			case err == nil:
				wins++
			case !errors.As(err, &rc):
				t.Fatalf("round %d: unexpected %v", round, err)
			case rc.Current != round+1:
				t.Fatalf("round %d: conflict reports revision %d", round, rc.Current)
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: %d winners", round, wins)
		}
	}
	revs, err := f.st.ListOdontogramRevisions(ctx, f.facA, f.patA, nil, 50)
	if err != nil || len(revs) != 3 || revs[0].Revision != 3 || revs[2].Revision != 1 {
		t.Fatalf("history: %+v %v", revs, err)
	}

	// reads and saves of different patients in parallel on the same tiny pool
	for i := range 10 {
		wg.Add(2)
		patient := f.patA2
		go func() {
			defer wg.Done()
			_, _ = f.st.CurrentOdontogram(ctx, f.facA, patient)
			_, _ = f.st.ListOdontogramRevisions(ctx, f.facA, f.patA, nil, 5)
		}()
		go func() {
			defer wg.Done()
			_, _ = f.saveChart(t, patient, 0, "", t0.Add(time.Duration(i)*time.Second), nil)
		}()
	}
	wg.Wait()
	if cur, _ := f.st.CurrentOdontogram(ctx, f.facA, f.patA2); cur.Revision != 1 {
		t.Errorf("one of the ten simultaneous first saves must win: revision %d", cur.Revision)
	}
}
