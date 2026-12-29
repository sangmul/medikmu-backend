package store_test

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// file inserts a ready sketch image row owned by the doctor and returns its id.
func (f *fixture) file(t *testing.T) string {
	t.Helper()
	var id string
	err := f.pool.QueryRow(t.Context(), `
		INSERT INTO files (owner_user_id, purpose, storage_key, file_name, content_type, size_bytes, sha256, status)
		VALUES ($1, 'sketch', 'k/' || gen_random_uuid()::text, 's.png', 'image/png', 1000, repeat('a', 64), 'ready') RETURNING id::text`, f.doc).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) sketch(patient, visit, record, template string) domain.Sketch {
	return domain.Sketch{PatientID: patient, VisitID: visit, RecordID: record, TemplateID: template, Title: "Sketch", Width: 920, Height: 690,
		Pins: []domain.Pin{{N: 1, X: 412.5, Y: 188, Color: "#c8451f", Title: "Papules", Note: "14"}}}
}

func TestSketchLifecycle(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	rec := f.newRecord(t, f.visit1, map[string]string{"s": "x"})

	in := f.sketch(f.patA, f.visit1, rec.ID, "face-front")
	in.FileID = f.file(t)
	sk, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0)
	if err != nil {
		t.Fatal(err)
	}
	if sk.ID == "" || sk.PatientID != f.patA || sk.VisitID != f.visit1 || sk.RecordID != rec.ID || sk.FileID != in.FileID || sk.Width != 920 ||
		len(sk.Pins) != 1 || sk.Pins[0].X != 412.5 || sk.Pins[0].Color != "#c8451f" || sk.CreatedBy.ID != f.doc || sk.CreatedBy.FullName != "dr. Anindya" || !sk.CreatedAt.Equal(t0) {
		t.Fatalf("sketch: %+v", sk)
	}
	got, err := f.st.GetSketch(ctx, f.facA, sk.ID)
	if err != nil || got.ID != sk.ID || len(got.Pins) != 1 {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := f.st.GetSketch(ctx, f.facB, sk.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("facility B reads A's sketch: %v", err)
	}

	t.Run("guards", func(t *testing.T) {
		for name, c := range map[string]struct {
			fac string
			in  domain.Sketch
			err error
		}{
			"patient of another facility":  {f.facA, f.sketch(f.patB, "", "", "blank"), domain.ErrNotFound},
			"facility B with A's patient":  {f.facB, f.sketch(f.patA, "", "", "blank"), domain.ErrNotFound},
			"visit of another patient":     {f.facA, f.sketch(f.patA, f.visitOtherPatien, "", "blank"), domain.ErrNotFound},
			"visit of another facility":    {f.facA, f.sketch(f.patA, f.visitB, "", "blank"), domain.ErrNotFound},
			"record of another patient":    {f.facA, f.sketch(f.patA2, "", rec.ID, "blank"), domain.ErrNotFound},
			"record of another facility":   {f.facB, f.sketch(f.patB, "", rec.ID, "blank"), domain.ErrNotFound},
			"unknown record":               {f.facA, f.sketch(f.patA, "", "e9999999-0000-4000-8000-000000000000", "blank"), domain.ErrNotFound},
			"file that does not exist":     {f.facA, f.sketch(f.patA, "", "", "blank"), domain.ErrNotFound},
			"file that belongs to another": {f.facA, f.sketch(f.patA, "", "", "blank"), domain.ErrNotFound},
		} {
			c.in.FileID = f.file(t)
			switch name {
			case "file that does not exist":
				c.in.FileID = "f9999999-0000-4000-8000-000000000000"
			case "file that belongs to another":
				c.in.FileID = in.FileID
			}
			if _, err := f.st.CreateSketch(ctx, c.fac, c.in, f.doc, t0); !errors.Is(err, c.err) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("signed record refuses new sketches", func(t *testing.T) {
		signed := f.newRecordFor(t, f.visit2)
		if _, err := f.st.SignRecord(ctx, f.facA, signed.ID, 1, f.doc, t0); err != nil {
			t.Fatal(err)
		}
		in := f.sketch(f.patA, f.visit2, signed.ID, "blank")
		in.FileID = f.file(t)
		if _, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0); !errors.Is(err, domain.ErrRecordSigned) {
			t.Fatalf("got %v", err)
		}
		var n int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM sketches WHERE encounter_id = $1`, signed.ID).Scan(&n)
		if n != 0 {
			t.Errorf("%d sketches on a signed record", n)
		}
	})

	t.Run("list: filters, order, paging, removed rows hidden", func(t *testing.T) {
		var ids []string
		for i, tpl := range []string{"body", "face-front", "face-front"} {
			in := f.sketch(f.patA, "", "", tpl)
			in.FileID = f.file(t)
			s, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0.Add(time.Duration(i+1)*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, s.ID)
		}
		all, err := f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{Limit: 10})
		if err != nil || len(all) != 4 || all[0].ID != ids[2] || all[3].ID != sk.ID {
			t.Fatalf("all: %v %v", all, err)
		}
		two, _ := f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{TemplateID: "face-front", Limit: 1})
		if len(two) != 2 || two[0].ID != ids[2] || two[1].ID != ids[1] { // limit+1 rows
			t.Fatalf("template, limit 1: %v", two)
		}
		next, _ := f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{TemplateID: "face-front", Limit: 5, Cursor: &domain.Cursor{At: two[0].CreatedAt, ID: two[0].ID}})
		if len(next) != 2 || next[0].ID != ids[1] || next[1].ID != sk.ID {
			t.Fatalf("after cursor: %v", next)
		}
		byVisit, _ := f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{VisitID: f.visit1, Limit: 10})
		byRec, _ := f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{RecordID: rec.ID, Limit: 10})
		if len(byVisit) != 1 || len(byRec) != 1 || byVisit[0].ID != sk.ID {
			t.Errorf("visit/record filters: %v %v", byVisit, byRec)
		}
		if other, _ := f.st.ListSketches(ctx, f.facB, f.patA, domain.SketchFilter{Limit: 10}); len(other) != 0 {
			t.Errorf("facility B lists A's sketches: %v", other)
		}

		if err := f.st.RemoveSketch(ctx, f.facB, ids[0], f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("remove from another facility: %v", err)
		}
		if err := f.st.RemoveSketch(ctx, f.facA, ids[0], f.doc, t0); err != nil {
			t.Fatal(err)
		}
		if err := f.st.RemoveSketch(ctx, f.facA, ids[0], f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("remove twice: %v", err)
		}
		if _, err := f.st.GetSketch(ctx, f.facA, ids[0]); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("get removed: %v", err)
		}
		if left, _ := f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{Limit: 10}); len(left) != 3 {
			t.Errorf("removed row listed: %d", len(left))
		}
		var kept int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM sketches WHERE id = $1 AND removed_at IS NOT NULL AND removed_by = $2`, ids[0], f.doc).Scan(&kept)
		if kept != 1 {
			t.Error("the removed row must stay for traceability")
		}
	})

	t.Run("sketch ids of a visit", func(t *testing.T) {
		in2 := f.sketch(f.patA, f.visit1, "", "body")
		in2.FileID = f.file(t)
		s2, err := f.st.CreateSketch(ctx, f.facA, in2, f.doc, t0.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		ids, err := f.st.SketchIDsForVisit(ctx, f.facA, f.visit1)
		if err != nil || !slices.Equal(ids, []string{sk.ID, s2.ID}) {
			t.Fatalf("%v %v", ids, err)
		}
		if other, _ := f.st.SketchIDsForVisit(ctx, f.facB, f.visit1); len(other) != 0 {
			t.Errorf("facility B sees A's visit sketches: %v", other)
		}
		if err := f.st.RemoveSketch(ctx, f.facA, s2.ID, f.doc, t0); err != nil {
			t.Fatal(err)
		}
		if ids, _ := f.st.SketchIDsForVisit(ctx, f.facA, f.visit1); !slices.Equal(ids, []string{sk.ID}) {
			t.Errorf("removed sketch listed: %v", ids)
		}
	})

	t.Run("discard", func(t *testing.T) {
		in := f.sketch(f.patA, "", "", "blank")
		in.FileID = f.file(t)
		s, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.DiscardSketch(ctx, f.facB, s.ID); err != nil { // wrong facility: nothing happens
			t.Fatal(err)
		}
		if _, err := f.st.GetSketch(ctx, f.facA, s.ID); err != nil {
			t.Fatalf("another facility discarded it: %v", err)
		}
		if err := f.st.DiscardSketch(ctx, f.facA, s.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.GetSketch(ctx, f.facA, s.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("after discard: %v", err)
		}
	})
}

// newRecordFor creates a draft on the visit (facility A, patient A).
func (f *fixture) newRecordFor(t *testing.T, visit string) domain.Record {
	t.Helper()
	return f.newRecord(t, visit, map[string]string{"s": "y"})
}

func TestSketchTableRules(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	in := f.sketch(f.patA, "", "", "blank")
	in.FileID = f.file(t)
	if _, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("one file, one sketch: %v", err)
	}
	for name, q := range map[string]string{
		"51 pins":       `UPDATE sketches SET pins = (SELECT jsonb_agg('{"n":1}'::jsonb) FROM generate_series(1, 51))`,
		"pins an array": `UPDATE sketches SET pins = '{}'::jsonb`,
		"width":         `UPDATE sketches SET width = 0`,
		"removed by":    `UPDATE sketches SET removed_by = created_by`,
	} {
		if _, err := f.pool.Exec(ctx, q); err == nil {
			t.Errorf("%s: the database accepted it", name)
		}
	}
}

// Pools with two connections: a store method that held a transaction and also asked the pool for a connection would
// hang here. Sketch creates, removes and reads run in parallel (none of them uses a transaction).
func TestParallelSketchWritesOnSmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx := t.Context()
	rec := f.newRecord(t, f.visit1, map[string]string{"s": "x"})

	t.Run("one image, many sketches: exactly one wins", func(t *testing.T) {
		in := f.sketch(f.patA, f.visit1, rec.ID, "blank")
		in.FileID = f.file(t)
		const n = 12
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.st.CreateSketch(ctx, f.facA, in, f.doc, t0)
			}()
		}
		wg.Wait()
		wins := 0
		for _, err := range errs {
			switch {
			case err == nil:
				wins++
			case !errors.Is(err, domain.ErrNotFound):
				t.Fatalf("unexpected: %v", err)
			}
		}
		if wins != 1 {
			t.Fatalf("wins=%d", wins)
		}
	})

	t.Run("sketches racing the signature of their record", func(t *testing.T) {
		rec2 := f.newRecordFor(t, f.visit2)
		const n = 10
		var wg sync.WaitGroup
		results := make([]error, n)
		for i := range n {
			in := f.sketch(f.patA, f.visit2, rec2.ID, "blank")
			in.FileID = f.file(t)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, results[i] = f.st.CreateSketch(ctx, f.facA, in, f.doc, t0)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.st.SignRecord(ctx, f.facA, rec2.ID, 1, f.doc, t0)
		}()
		wg.Wait()
		var created int
		for _, err := range results {
			if err != nil && !errors.Is(err, domain.ErrRecordSigned) {
				t.Fatalf("unexpected: %v", err)
			}
			if err == nil {
				created++
			}
		}
		var stored int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM sketches WHERE encounter_id = $1`, rec2.ID).Scan(&stored); err != nil || stored != created {
			t.Fatalf("stored=%d reported=%d %v", stored, created, err)
		}
		// whatever was stored was stored before the signature: nothing can be added now
		in := f.sketch(f.patA, f.visit2, rec2.ID, "blank")
		in.FileID = f.file(t)
		if _, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0); !errors.Is(err, domain.ErrRecordSigned) {
			t.Errorf("after signing: %v", err)
		}
	})

	t.Run("mixed creates, reads and removes", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := range 16 {
			in := f.sketch(f.patA, "", "", "blank")
			in.FileID = f.file(t)
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := f.st.CreateSketch(ctx, f.facA, in, f.doc, t0.Add(time.Duration(i)*time.Second))
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = f.st.ListSketches(ctx, f.facA, f.patA, domain.SketchFilter{Limit: 5})
				_, _ = f.st.SketchIDsForVisit(ctx, f.facA, f.visit1)
				if i%2 == 0 {
					if err := f.st.RemoveSketch(ctx, f.facA, s.ID, f.doc, t0); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		var n int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM sketches WHERE patient_id = $1 AND encounter_id IS NULL AND removed_at IS NULL`, f.patA).Scan(&n)
		if n != 8 {
			t.Errorf("%d sketches left, want 8", n)
		}
	})
}
