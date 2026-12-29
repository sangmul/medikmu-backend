package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

func (f *fixture) held(t *testing.T, visit string, codes ...string) domain.Order {
	t.Helper()
	o, err := f.st.CreateOrder(t.Context(), f.facA, f.order(t, f.patA, visit, t0, codes...))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (f *fixture) save(t *testing.T, fac, id string, in domain.ResultSave) (domain.Saved, error) {
	t.Helper()
	if in.EnteredBy == "" {
		in.EnteredBy = f.doc
	}
	if in.At.IsZero() {
		in.At = t0.Add(time.Hour)
	}
	return f.st.SaveResult(t.Context(), fac, id, in)
}

func v(code string, value, low, high float64, flag string) domain.Value {
	return domain.Value{AnalyteCode: code, Name: code, Value: value, Unit: "u", RefLow: low, RefHigh: high, Flag: flag}
}

func TestSaveReviewAndRead(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	o := f.held(t, f.visitA, "CBC", "DENGUE_NS1")
	cbc, ns1 := o.Items[0].ResultID, o.Items[1].ResultID
	if o.Items[0].TestCode != "CBC" {
		t.Fatalf("items: %+v", o.Items)
	}

	// Before anything is entered.
	r, err := f.st.GetResult(ctx, f.facA, cbc)
	if err != nil || r.Status != "waiting_for_sample" || r.Flag != "" || len(r.Values) != 0 || len(r.Analytes) != 4 || r.Analytes[0].Code != "HGB" ||
		r.Patient.FullName != "Salsabila" || r.Patient.BirthDate != "2024-07-14" || r.Patient.Sex != "F" || r.OrderedBy.FullName != "dr. Anindya" ||
		!r.WaitForVisit || r.VisitID != f.visitA || r.EnteredBy != nil || r.ResultedAt != nil || r.Reviewed() || r.Day != "" {
		t.Fatalf("fresh result: %+v %v", r, err)
	}
	if _, err := f.st.ReviewResult(ctx, f.facA, cbc, f.doc, "too early", t0); !errors.Is(err, domain.ErrResultPending) {
		t.Errorf("review a pending result: %v", err)
	}

	// The first of two held results does not return the visit; the second does.
	vals := []domain.Value{v("HGB", 10.1, 11, 14, "low"), v("WBC", 14.8, 6, 14, "high")}
	late := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC) // 03:00 the next day in Jakarta
	saved, err := f.save(t, f.facA, cbc, domain.ResultSave{Values: vals, Flag: "abnormal", Comment: "check", At: late, SetCollect: true})
	if err != nil || saved.LastHeld || saved.WasResulted {
		t.Fatalf("save 1: %+v %v", saved, err)
	}
	r = saved.Result
	if r.Status != "resulted" || r.Flag != "abnormal" || len(r.Values) != 2 || r.Values[0] != vals[0] || r.Comment != "check" || r.EnteredBy == nil || r.EnteredBy.FullName != "dr. Anindya" ||
		r.CollectedAt == nil || !r.CollectedAt.Equal(late) || !r.ResultedAt.Equal(late) || r.Day != "2026-12-03" {
		t.Fatalf("saved: %+v", r)
	}
	if got, _ := f.st.GetOrder(ctx, f.facA, o.ID); got.Status != "open" || got.Items[0].Status != "resulted" {
		t.Errorf("order after one of two: %+v", got)
	}
	saved, err = f.save(t, f.facA, ns1, domain.ResultSave{Flag: "normal", SetCollect: true})
	if err != nil || !saved.LastHeld {
		t.Fatalf("save 2: %+v %v", saved, err)
	}
	if got, _ := f.st.GetOrder(ctx, f.facA, o.ID); got.Status != "completed" {
		t.Errorf("order %s, want completed", got.Status)
	}
	// An order does not complete while a test is still out, and the completed order keeps no held orders.
	if n, _ := f.st.HeldOrders(ctx, f.facA, f.visitA); n != 0 {
		t.Errorf("held orders of a completed order: %d", n)
	}
	// A correction: same row, replaced snapshot; flag and previous flag are reported.
	saved, err = f.save(t, f.facA, cbc, domain.ResultSave{Values: []domain.Value{v("HGB", 12, 11, 14, "normal")}, Flag: "normal"})
	if err != nil || !saved.WasResulted || saved.PrevFlag != "abnormal" || len(saved.Result.Values) != 1 || saved.Result.CollectedAt == nil || !saved.Result.CollectedAt.Equal(late) {
		t.Fatalf("correction: %+v %v", saved, err)
	}
	if !saved.LastHeld {
		t.Error("a correction of the last held result must report LastHeld again so a failed visit move can be repeated")
	}

	// Review.
	rv, err := f.st.ReviewResult(ctx, f.facA, cbc, f.doc, "Mild anemia", t0.Add(2*time.Hour))
	if err != nil || !rv.Reviewed() || rv.ReviewedBy == nil || rv.ReviewedBy.ID != f.doc || rv.Interpretation != "Mild anemia" || !rv.ReviewedAt.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("review: %+v %v", rv, err)
	}
	if _, err := f.st.ReviewResult(ctx, f.facA, cbc, f.doc, "again", t0); !errors.Is(err, domain.ErrAlreadyReviewed) {
		t.Errorf("review twice: %v", err)
	}
	if _, err := f.save(t, f.facA, cbc, domain.ResultSave{Flag: "normal"}); !errors.Is(err, domain.ErrAlreadyReviewed) {
		t.Errorf("save after review: %v", err)
	}
	if got, _ := f.st.GetResult(ctx, f.facA, cbc); got.Interpretation != "Mild anemia" || len(got.Values) != 1 {
		t.Errorf("a refused save changed the result: %+v", got)
	}

	// Another facility sees nothing and changes nothing.
	if _, err := f.st.GetResult(ctx, f.facB, ns1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := f.save(t, f.facB, ns1, domain.ResultSave{Flag: "normal"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("save: %v", err)
	}
	if _, err := f.st.ReviewResult(ctx, f.facB, ns1, f.doc, "", t0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("review: %v", err)
	}
	if _, err := f.st.GetResult(ctx, f.facA, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}
	// A cancelled result cannot be saved or reviewed.
	c := f.held(t, "", "CRP")
	if _, _, err := f.st.CancelOrder(ctx, f.facA, c.ID, f.doc, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.save(t, f.facA, c.Items[0].ResultID, domain.ResultSave{Flag: "normal"}); !errors.Is(err, domain.ErrResultCancelled) {
		t.Errorf("save cancelled: %v", err)
	}
	if _, err := f.st.ReviewResult(ctx, f.facA, c.Items[0].ResultID, f.doc, "", t0); !errors.Is(err, domain.ErrResultCancelled) {
		t.Errorf("review cancelled: %v", err)
	}
}

func TestListCountsAndFilters(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	// Facility A: CBC resulted abnormal, CRP resulted normal then reviewed, URINALYSIS pending, outside DENGUE_NS1 with a document and no flag.
	o1 := f.held(t, "", "CBC", "CRP", "URINALYSIS")
	ext := f.order(t, f.patA, "", t0.Add(time.Minute), "DENGUE_NS1")
	ext.Destination, ext.WaitForVisit, ext.ExternalLabName = domain.DestExternal, false, "Prodia"
	oe, err := f.st.CreateOrder(ctx, f.facA, ext)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.save(t, f.facA, o1.Items[0].ResultID, domain.ResultSave{Values: []domain.Value{v("HGB", 9, 11, 14, "low")}, Flag: "abnormal", At: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.save(t, f.facA, o1.Items[1].ResultID, domain.ResultSave{Values: []domain.Value{v("CRP", 1, 0, 5, "normal")}, Flag: "normal", At: t0.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ReviewResult(ctx, f.facA, o1.Items[1].ResultID, f.doc, "fine", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.save(t, f.facA, oe.Items[0].ResultID, domain.ResultSave{At: t0.Add(4 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Facility B has one pending result of its own.
	ob := f.order(t, f.patB, "", t0, "CRP")
	ob.Tests = f.tests(t, f.facB, "CRP")
	if _, err := f.st.CreateOrder(ctx, f.facB, ob); err != nil {
		t.Fatal(err)
	}

	list := func(fac string, flt domain.ResultFilter) []domain.Result {
		t.Helper()
		if flt.Limit == 0 {
			flt.Limit = 20
		}
		rows, err := f.st.ListResults(ctx, fac, flt)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	codes := func(rows []domain.Result) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.TestCode)
		}
		return out
	}
	eq := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	for _, tc := range []struct {
		name string
		flt  domain.ResultFilter
		want []string
	}{
		{"all, newest result first, pending by order time", domain.ResultFilter{}, []string{"DENGUE_NS1", "CRP", "CBC", "URINALYSIS"}},
		{"pending", domain.ResultFilter{Status: "pending"}, []string{"URINALYSIS"}},
		{"to review", domain.ResultFilter{Status: "to_review"}, []string{"DENGUE_NS1", "CBC"}},
		{"abnormal", domain.ResultFilter{Status: "abnormal"}, []string{"CBC"}},
		{"reviewed", domain.ResultFilter{Status: "reviewed"}, []string{"CRP"}},
		{"outside labs", domain.ResultFilter{Destination: "external"}, []string{"DENGUE_NS1"}},
		{"test code", domain.ResultFilter{TestCode: "CRP"}, []string{"CRP"}},
		{"order", domain.ResultFilter{OrderID: oe.ID}, []string{"DENGUE_NS1"}},
		{"patient", domain.ResultFilter{PatientID: f.patA}, []string{"DENGUE_NS1", "CRP", "CBC", "URINALYSIS"}},
		{"another patient", domain.ResultFilter{PatientID: f.patB}, nil},
		{"resulted only", domain.ResultFilter{ResultedOnly: true}, []string{"DENGUE_NS1", "CRP", "CBC"}},
		{"from", domain.ResultFilter{From: "2026-12-03"}, nil},
		{"to", domain.ResultFilter{To: "2026-12-02", Status: "reviewed"}, []string{"CRP"}},
	} {
		if got := codes(list(f.facA, tc.flt)); !eq(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	// Counts ignore the status tab and the page, honour the other filters.
	c, err := f.st.ResultCounts(ctx, f.facA, domain.ResultFilter{Status: "reviewed", Limit: 1})
	if err != nil || c != (domain.ResultCounts{All: 4, Pending: 1, ToReview: 2, Abnormal: 1, Reviewed: 1}) {
		t.Errorf("counts: %+v %v", c, err)
	}
	if c, _ := f.st.ResultCounts(ctx, f.facA, domain.ResultFilter{Destination: "external"}); c != (domain.ResultCounts{All: 1, ToReview: 1}) {
		t.Errorf("counts of outside labs: %+v", c)
	}
	// Facility isolation.
	if got := codes(list(f.facB, domain.ResultFilter{})); !eq(got, []string{"CRP"}) {
		t.Errorf("facility B: %v", got)
	}
	if c, _ := f.st.ResultCounts(ctx, f.facB, domain.ResultFilter{}); c != (domain.ResultCounts{All: 1, Pending: 1}) {
		t.Errorf("facility B counts: %+v", c)
	}
	if rows := list(f.facB, domain.ResultFilter{PatientID: f.patA}); len(rows) != 0 {
		t.Errorf("facility B by A's patient: %v", codes(rows))
	}
	// Keyset pagination: a page of one at a time visits every row once.
	var seen []string
	var cur *domain.Cursor
	for range 10 {
		rows := list(f.facA, domain.ResultFilter{Limit: 1, Cursor: cur})
		seen = append(seen, codes(rows[:1])...)
		if len(rows) < 2 {
			break
		}
		cur = &domain.Cursor{At: rows[0].SortAt(), ID: rows[0].ID}
	}
	if !eq(seen, []string{"DENGUE_NS1", "CRP", "CBC", "URINALYSIS"}) {
		t.Errorf("pages: %v", seen)
	}
	// The chart's pending counter.
	if n, _ := f.st.PendingForPatient(ctx, f.facA, f.patA); n != 1 {
		t.Errorf("pending: %d", n)
	}
	if n, _ := f.st.PendingForPatient(ctx, f.facB, f.patA); n != 0 {
		t.Errorf("pending across facilities: %d", n)
	}
}

func TestPatientValues(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	day := func(i int) time.Time { return time.Date(2026, 12, 1+i, 3, 0, 0, 0, time.UTC) }
	for i, hgb := range []float64{9, 10.5, 12} {
		o, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, "", day(i), "CBC"))
		if err != nil {
			t.Fatal(err)
		}
		flag := "low"
		if hgb >= 11 {
			flag = "normal"
		}
		if _, err := f.save(t, f.facA, o.Items[0].ResultID, domain.ResultSave{Values: []domain.Value{v("HGB", hgb, 11, 14, flag), v("WBC", 7, 6, 14, "normal")}, Flag: "abnormal", At: day(i)}); err != nil {
			t.Fatal(err)
		}
	}
	// A pending result and another patient's result add nothing.
	if _, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, "", day(5), "CBC")); err != nil {
		t.Fatal(err)
	}
	series, err := f.st.PatientValues(ctx, f.facA, f.patA, domain.ValueQuery{Code: "HGB", Limit: 24})
	if err != nil || len(series) != 3 || series[0].Value != 9 || series[2].Value != 12 || series[0].Date != "2026-12-01" || series[0].Flag != "low" || series[0].RefLow != 11 || series[0].Unit != "u" {
		t.Fatalf("series: %+v %v", series, err)
	}
	if lim, _ := f.st.PatientValues(ctx, f.facA, f.patA, domain.ValueQuery{Code: "HGB", Limit: 2}); len(lim) != 2 || lim[0].Value != 10.5 || lim[1].Value != 12 {
		t.Errorf("limit keeps the newest, oldest first: %+v", lim)
	}
	if rng, _ := f.st.PatientValues(ctx, f.facA, f.patA, domain.ValueQuery{Code: "HGB", From: "2026-12-02", To: "2026-12-02", Limit: 24}); len(rng) != 1 || rng[0].Value != 10.5 {
		t.Errorf("range: %+v", rng)
	}
	latest, err := f.st.PatientValues(ctx, f.facA, f.patA, domain.ValueQuery{Latest: true, Limit: 24})
	if err != nil || len(latest) != 2 || latest[0].AnalyteCode != "HGB" || latest[0].Value != 12 || latest[1].AnalyteCode != "WBC" || latest[1].Date != "2026-12-03" {
		t.Errorf("latest: %+v %v", latest, err)
	}
	if got, _ := f.st.PatientValues(ctx, f.facB, f.patA, domain.ValueQuery{Latest: true, Limit: 24}); len(got) != 0 {
		t.Errorf("other facility: %+v", got)
	}
	if got, _ := f.st.PatientValues(ctx, f.facA, f.patB, domain.ValueQuery{Latest: true, Limit: 24}); len(got) != 0 {
		t.Errorf("other patient: %+v", got)
	}
	if got, _ := f.st.PatientValues(ctx, f.facA, f.patA, domain.ValueQuery{Code: "HBA1C", Limit: 24}); len(got) != 0 {
		t.Errorf("unknown analyte: %+v", got)
	}
}

// TestParallelEntriesDoNotDeadlockASmallPool enters results concurrently on a pool of two connections. The save
// transaction takes an advisory lock, the order row and the result row on its own connection and re-reads the saved
// row only after it ended; a transaction that asked the pool for a second connection meanwhile would deadlock here.
// Exactly one of the parallel entries of one visit must be the last held one.
func TestParallelEntriesDoNotDeadlockASmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	const n = 8
	var results []string
	for range n { // eight held orders of one visit, one test each
		o, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, f.visitA, t0, "CRP"))
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, o.Items[0].ResultID)
	}
	// And one order with two tests whose results are entered in parallel too: it completes exactly once.
	two, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, "", t0, "CBC", "CRP"))
	if err != nil {
		t.Fatal(err)
	}
	results = append(results, two.Items[0].ResultID, two.Items[1].ResultID)

	var wg sync.WaitGroup
	saved := make([]domain.Saved, len(results))
	errs := make([]error, len(results))
	for i, id := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			saved[i], errs[i] = f.st.SaveResult(ctx, f.facA, id, domain.ResultSave{Flag: "normal", EnteredBy: f.doc, At: t0.Add(time.Hour), SetCollect: true})
		}()
	}
	// Reads and reviews keep working while entries run.
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.st.ListResults(ctx, f.facA, domain.ResultFilter{Limit: 5})
			_, _ = f.st.GetResult(ctx, f.facA, results[i])
		}()
	}
	wg.Wait()
	last := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("entry %d: %v", i, errs[i])
		}
		if saved[i].Result.Status != "resulted" {
			t.Errorf("entry %d: %+v", i, saved[i].Result)
		}
		if i < n && saved[i].LastHeld {
			last++
		}
		if i >= n && saved[i].LastHeld {
			t.Errorf("an order that does not hold a visit reported LastHeld")
		}
	}
	if last != 1 {
		t.Errorf("%d entries reported being the last held result of the visit, want exactly 1", last)
	}
	if got, _ := f.st.GetOrder(ctx, f.facA, two.ID); got.Status != "completed" {
		t.Errorf("order with two parallel entries: %s", got.Status)
	}
}
