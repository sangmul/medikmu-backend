package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// pharmacies adds three pharmacy facilities: P1 owned by the clinic's own account (in house), P2 owned by someone else,
// P3 that did not opt in; plus users of P1 and P2.
type pharmacies struct {
	p1, p2, p3 string
	apt1, apt2 string
}

func (f *fixture) pharmacies(t *testing.T) pharmacies {
	t.Helper()
	var p pharmacies
	one := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := f.pool.QueryRow(t.Context(), q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(&p.apt1, `INSERT INTO users (email, password_hash, full_name) VALUES ('apt1@p.test', 'x', 'apt. Wulan') RETURNING id::text`)
	one(&p.apt2, `INSERT INTO users (email, password_hash, full_name) VALUES ('apt2@p.test', 'x', 'apt. Rina') RETURNING id::text`)
	f.exec(t, `UPDATE facilities SET created_by = $1 WHERE id = $2`, f.doc, f.facA)
	pharmacy := func(dst *string, name, owner string, accepts bool) {
		one(dst, `INSERT INTO facilities (name, kind, address, phone, created_by) VALUES ($1, 'pharmacy', 'Jl. Kemang Raya No. 18', '+622171912399', $2) RETURNING id::text`, name, owner)
		f.exec(t, `INSERT INTO facility_settings (facility_id, accepts_prescriptions) VALUES ($1, $2)`, *dst, accepts)
	}
	pharmacy(&p.p1, "Apotek Klinik Sehat Bersama", f.doc, true)
	pharmacy(&p.p2, "Apotek Sehat Sentosa", p.apt1, true)
	pharmacy(&p.p3, "Apotek Tutup", p.apt2, false)
	return p
}

func (f *fixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// sendTo creates a draft and signs it to a pharmacy.
func (f *fixture) sendTo(t *testing.T, ph string, when time.Time) domain.Prescription {
	t.Helper()
	p := f.draft(t, f.doc, when)
	_, err := f.st.Sign(t.Context(), f.facA, p.ID, domain.SignInput{ActorID: f.doc, Destination: domain.Destination{Kind: "pharmacy", PharmacyID: ph, PharmacyName: "Apotek"},
		Status: "sent_to_pharmacy", At: when, ExpectedUpdatedAt: p.UpdatedAt})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	return p
}

func TestPharmacyDirectory(t *testing.T) {
	f := newFixture(t, 10)
	p := f.pharmacies(t)
	list, err := f.st.Directory(t.Context(), f.facA, domain.PharmacyQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != p.p1 || list[0].Kind != "in_house" || !list[0].IsDefault || list[1].ID != p.p2 || list[1].Kind != "external" || list[1].IsDefault ||
		list[0].Address == "" || list[0].Phone != "+622171912399" {
		t.Errorf("directory: %+v", list)
	}
	if list, _ := f.st.Directory(t.Context(), f.facA, domain.PharmacyQuery{Q: "sentosa", Limit: 50}); len(list) != 1 || list[0].ID != p.p2 {
		t.Errorf("q: %+v", list)
	}
	if list, _ := f.st.Directory(t.Context(), f.facA, domain.PharmacyQuery{Q: "%", Limit: 50}); len(list) != 0 {
		t.Errorf("a wildcard in q matches nothing: %+v", list)
	}
	if list, _ := f.st.Directory(t.Context(), f.facA, domain.PharmacyQuery{Limit: 1}); len(list) != 1 {
		t.Errorf("limit: %+v", list)
	}
	// A clinic owned by someone else has no in-house pharmacy.
	if list, _ := f.st.Directory(t.Context(), f.facB, domain.PharmacyQuery{Limit: 50}); len(list) != 2 || list[0].Kind != "external" || list[0].IsDefault {
		t.Errorf("clinic B: %+v", list)
	}
	for name, id := range map[string]string{"not opted in": p.p3, "a clinic": f.facB, "unknown": "00000000-0000-4000-8000-000000000000", "not an id": "x"} {
		if _, err := f.st.Pharmacy(t.Context(), f.facA, id); !errors.Is(err, domain.ErrPharmacyNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if ph, err := f.st.Pharmacy(t.Context(), f.facA, p.p2); err != nil || ph.Name != "Apotek Sehat Sentosa" {
		t.Errorf("pharmacy: %+v %v", ph, err)
	}
	if _, err := f.st.Pharmacy(t.Context(), p.p1, p.p1); !errors.Is(err, domain.ErrPharmacyNotFound) {
		t.Errorf("a pharmacy does not send to itself: %v", err)
	}
}

// A clinic of class pratama or utama is its own pharmacy: it lists itself first and can send a prescription to itself.
func TestOwnPharmacyOfAClinic(t *testing.T) {
	f := newFixture(t, 10)
	p := f.pharmacies(t)
	for name, want := range map[string]bool{"bersama": false, "pratama": true, "utama": true} {
		f.exec(t, `UPDATE facilities SET clinic_class = $1 WHERE id = $2`, name, f.facA)
		list, err := f.st.Directory(t.Context(), f.facA, domain.PharmacyQuery{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		_, perr := f.st.Pharmacy(t.Context(), f.facA, f.facA)
		if want {
			if len(list) != 3 || list[0].ID != f.facA || list[0].Kind != "in_house" || !list[0].IsDefault || list[1].ID != p.p1 || list[1].IsDefault || perr != nil {
				t.Errorf("%s: %+v %v", name, list, perr)
			}
			if q, _ := f.st.Directory(t.Context(), f.facA, domain.PharmacyQuery{Q: "sentosa", Limit: 50}); len(q) != 1 || q[0].ID != p.p2 {
				t.Errorf("%s q: %+v", name, q)
			}
		} else if len(list) != 2 || list[0].ID != p.p1 || !errors.Is(perr, domain.ErrPharmacyNotFound) {
			t.Errorf("%s: %+v %v", name, list, perr)
		}
	}
	// Another clinic never lists, or reaches, this one.
	if _, err := f.st.Pharmacy(t.Context(), f.facB, f.facA); !errors.Is(err, domain.ErrPharmacyNotFound) {
		t.Errorf("another clinic's own pharmacy: %v", err)
	}
	// The prescription lands in the clinic's own queue.
	f.exec(t, `UPDATE facilities SET clinic_class = 'pratama' WHERE id = $1`, f.facA)
	rx := f.sendTo(t, f.facA, at)
	rows, _, err := f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: f.facA, Statuses: domain.DefaultQueue, Limit: 50, Now: at})
	if err != nil || len(rows) != 1 || rows[0].ID != rx.ID || rows[0].PrescriberFacilityID != f.facA {
		t.Errorf("own queue: %+v %v", rows, err)
	}
}

func TestPharmacyFlowAndIsolation(t *testing.T) {
	f := newFixture(t, 10)
	ph := f.pharmacies(t)
	rx := f.sendTo(t, ph.p1, at)
	paperRx := f.draft(t, f.doc, at)
	f.sign(t, paperRx, at)
	f.draft(t, f.doc, at) // a draft

	rows, counts, err := f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: domain.DefaultQueue, Limit: 50, Now: at})
	if err != nil || len(rows) != 1 || counts.SentToPharmacy != 1 || counts.Preparing != 0 {
		t.Fatalf("queue: %+v %+v %v", rows, counts, err)
	}
	r := rows[0]
	if r.ID != rx.ID || r.Number == "" || r.Patient.FullName != "Salsabila" || r.Patient.BirthDate != "2024-07-14" || r.Patient.Sex != "F" || r.Patient.PaymentType != "private" ||
		r.Patient.Allergies == nil || r.PrescriberName != "dr. Anindya" || r.PrescriberFacility != "Klinik A" || r.WeightKg == nil || *r.WeightKg != 11.8 ||
		len(r.Items) != 2 || r.Items[1].Compound == nil || len(r.Items[1].Compound.Ingredients) != 2 || !r.SentAt.Equal(at) {
		t.Errorf("row: %+v", r)
	}
	// Another pharmacy and the clinics see nothing of it.
	for name, id := range map[string]string{"p2": ph.p2, "clinic A": f.facA, "clinic B": f.facB, "p3": ph.p3} {
		rows, counts, err := f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: id, Statuses: domain.PharmacyStatuses, Limit: 50, Now: at})
		if err != nil || len(rows) != 0 || counts.SentToPharmacy != 0 {
			t.Errorf("%s sees %+v %+v %v", name, rows, counts, err)
		}
		if _, err := f.st.PharmacyGet(t.Context(), id, rx.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s get: %v", name, err)
		}
		if _, err := f.st.PharmacyTransition(t.Context(), id, rx.ID, domain.TransitionInput{To: "preparing", ActorID: ph.apt1, At: at}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s transition: %v", name, err)
		}
	}
	// The paper copy of the same clinic is not reachable through any pharmacy id.
	if _, err := f.st.PharmacyGet(t.Context(), ph.p1, paperRx.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("paper copy: %v", err)
	}
	if _, err := f.st.PharmacyGet(t.Context(), "x", rx.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad pharmacy id: %v", err)
	}

	// verify -> ready -> collect, each under the pharmacy's own facility.
	t1, t2, t3 := at.Add(time.Minute), at.Add(2*time.Minute), at.Add(3*time.Minute)
	v, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "preparing", ActorID: ph.apt1, Note: "substitute brand", At: t1})
	if err != nil || v.Status != "preparing" || v.VerifiedByName != "apt. Wulan" || v.VerifiedAt == nil || !v.VerifiedAt.Equal(t1) || v.PharmacyNote != "substitute brand" {
		t.Fatalf("verify: %+v %v", v, err)
	}
	if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "preparing", ActorID: ph.apt2, At: t1}); err == nil {
		t.Error("verify twice")
	} else {
		var it *domain.InvalidTransitionError
		if !errors.As(err, &it) || it.From != "preparing" {
			t.Errorf("verify twice: %v", err)
		}
	}
	if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "collected", ActorID: ph.apt1, At: t1, Collection: &domain.Collection{Kind: "patient_or_guardian"}}); err == nil {
		t.Error("collect before ready")
	}
	// The clinic may not void it, nor edit its lines, once the pharmacy is preparing.
	if err := f.st.Void(t.Context(), f.facA, rx.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: t1}); !errors.Is(err, domain.ErrInPreparation) {
		t.Errorf("void: %v", err)
	}
	if _, err := f.st.ReplaceDraft(t.Context(), f.facA, rx.ID, domain.DraftContent{Items: items()[:1], At: t1}); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("edit: %v", err)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescription_items SET name = 'x' WHERE prescription_id = $1`, rx.ID); err == nil {
		t.Error("the database lets the lines of a prepared prescription change")
	}
	if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "ready_for_pickup", ActorID: ph.apt1, At: t2}); err != nil {
		t.Fatal(err)
	}
	c, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "collected", ActorID: ph.apt2, At: t3,
		Collection: &domain.Collection{Kind: "other", CollectorName: "Pak Budi (uncle)"}})
	if err != nil || c.Status != "collected" || c.CollectedByName != "Pak Budi (uncle)" || c.CollectedAt == nil || len(c.History) != 4 {
		t.Fatalf("collect: %+v %v", c, err)
	}
	_, counts, _ = f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: domain.DefaultQueue, Limit: 50, Now: t3})
	if counts.CollectedToday != 1 || counts.SentToPharmacy != 0 {
		t.Errorf("counts: %+v", counts)
	}
	_, counts, _ = f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: domain.DefaultQueue, Limit: 50, Now: t3.AddDate(0, 0, 2)})
	if counts.CollectedToday != 0 {
		t.Errorf("collected two days ago is not today: %+v", counts)
	}

	// The prescriber's own read shows every step of the history (the pharmacy's steps carry the pharmacy's facility id).
	got, err := f.st.Get(t.Context(), f.facA, rx.ID)
	if err != nil || got.Status != "collected" || got.VerifiedByName != "apt. Wulan" || got.CollectedByName != "Pak Budi (uncle)" || got.PharmacyNote != "substitute brand" ||
		got.SentAt == nil || got.ReadyAt == nil || len(got.History) != 4 || got.History[3].Status != "collected" {
		t.Errorf("prescriber view: %+v %v", got, err)
	}
	// A collected prescription is terminal.
	if err := f.st.Void(t.Context(), f.facA, rx.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: t3}); !errors.Is(err, domain.ErrCollected) {
		t.Errorf("void collected: %v", err)
	}
}

func TestPharmacyCollectedByThePatientShowsTheirName(t *testing.T) {
	f := newFixture(t, 10)
	ph := f.pharmacies(t)
	rx := f.sendTo(t, ph.p1, at)
	for _, to := range []string{"preparing", "ready_for_pickup"} {
		if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: to, ActorID: ph.apt1, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "collected", ActorID: ph.apt1, At: at, Collection: &domain.Collection{Kind: "patient_or_guardian"}})
	if err != nil || c.CollectedByName != "Salsabila" {
		t.Errorf("%+v %v", c, err)
	}
}

func TestPharmacyReturnResendAndEditWindow(t *testing.T) {
	f := newFixture(t, 10)
	ph := f.pharmacies(t)
	rx := f.sendTo(t, ph.p1, at)
	ret, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "returned_to_doctor", ActorID: ph.apt1, Reason: "Dose too high", Note: "call us", At: at.Add(time.Minute)})
	if err != nil || ret.Status != "returned_to_doctor" || ret.ReturnReason != "Dose too high" {
		t.Fatalf("return: %+v %v", ret, err)
	}
	if rows, _, _ := f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: domain.DefaultQueue, Limit: 50, Now: at}); len(rows) != 0 {
		t.Errorf("a returned prescription leaves the default queue: %+v", rows)
	}
	if rows, _, _ := f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: []string{"returned_to_doctor"}, Limit: 50, Now: at}); len(rows) != 1 {
		t.Errorf("returned filter: %+v", rows)
	}

	// While returned, the doctor can correct lines and weight (the triggers allow it); nothing else changes.
	cur, _ := f.st.Get(t.Context(), f.facA, rx.ID)
	kg := 12.0
	edited, err := f.st.ReplaceDraft(t.Context(), f.facA, rx.ID, domain.DraftContent{VisitID: f.visitA, WeightKg: &kg, WeightSource: "manual", Items: items()[:1], At: at.Add(2 * time.Minute)})
	if err != nil || len(edited.Items) != 1 || *edited.WeightKg != 12.0 || edited.Number != cur.Number || edited.Status != "returned_to_doctor" {
		t.Fatalf("edit returned: %+v %v", edited, err)
	}
	f.exec(t, `UPDATE prescriptions SET patient_id = patient_id WHERE id = $1`, rx.ID)
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescriptions SET number = 'RX-99-000001' WHERE id = $1`, rx.ID); err == nil {
		t.Error("the number of a returned prescription changed")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescriptions SET doctor_user_id = $2 WHERE id = $1`, rx.ID, f.doc2); err == nil {
		t.Error("the author of a returned prescription changed")
	}

	// Resend: a stale view is refused, a pharmacy-bound state is required, then it goes out again.
	in := domain.ResendInput{ActorID: f.doc, Destination: domain.Destination{Kind: "pharmacy", PharmacyID: ph.p2, PharmacyName: "Apotek Sehat Sentosa"}, At: at.Add(3 * time.Minute), ExpectedUpdatedAt: cur.UpdatedAt}
	if err := f.st.Resend(t.Context(), f.facA, rx.ID, in); !errors.Is(err, domain.ErrChanged) {
		t.Errorf("stale: %v", err)
	}
	if err := f.st.Resend(t.Context(), f.facB, rx.ID, in); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
	in.ExpectedUpdatedAt = edited.UpdatedAt
	if err := f.st.Resend(t.Context(), f.facA, rx.ID, in); err != nil {
		t.Fatal(err)
	}
	var it *domain.InvalidTransitionError
	if err := f.st.Resend(t.Context(), f.facA, rx.ID, in); !errors.As(err, &it) || it.From != "sent_to_pharmacy" {
		t.Errorf("resend twice: %v", err)
	}
	got, _ := f.st.Get(t.Context(), f.facA, rx.ID)
	if got.Status != "sent_to_pharmacy" || got.Number != cur.Number || got.ReturnReason != "" || got.PharmacyNote != "" || got.VerifiedByName != "" || got.Destination.PharmacyID != ph.p2 ||
		len(got.History) != 3 || got.History[1].Status != "returned_to_doctor" {
		t.Errorf("after resend: %+v", got)
	}
	// It moved to the other pharmacy: the first no longer sees it, the second does.
	if _, err := f.st.PharmacyGet(t.Context(), ph.p1, rx.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("old pharmacy: %v", err)
	}
	if r, err := f.st.PharmacyGet(t.Context(), ph.p2, rx.ID); err != nil || len(r.Items) != 1 || r.PharmacyNote != "" {
		t.Errorf("new pharmacy: %+v %v", r, err)
	}
	// A returned prescription can be voided; a draft cannot be resent.
	rx2 := f.sendTo(t, ph.p1, at)
	if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx2.ID, domain.TransitionInput{To: "returned_to_doctor", ActorID: ph.apt1, Reason: "no stock", At: at}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Void(t.Context(), f.facA, rx2.ID, domain.VoidInput{ActorID: f.doc, Reason: "not needed", At: at}); err != nil {
		t.Errorf("void returned: %v", err)
	}
	d := f.draft(t, f.doc, at)
	if err := f.st.Resend(t.Context(), f.facA, d.ID, domain.ResendInput{Destination: in.Destination, At: at, ExpectedUpdatedAt: d.UpdatedAt}); !errors.As(err, &it) {
		t.Errorf("resend a draft: %v", err)
	}
}

func TestPharmacyDatabaseConstraints(t *testing.T) {
	f := newFixture(t, 10)
	rx := f.draft(t, f.doc, at)
	f.sign(t, rx, at) // paper copy
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescriptions SET status = 'preparing' WHERE id = $1`, rx.ID); err == nil {
		t.Error("a paper copy cannot be at a pharmacy")
	}
}

func TestPharmacyDispenseFailureRollsBack(t *testing.T) {
	f := newFixture(t, 10)
	ph := f.pharmacies(t)
	rx := f.sendTo(t, ph.p1, at)
	for _, to := range []string{"preparing", "ready_for_pickup"} {
		if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: to, ActorID: ph.apt1, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	boom := errors.New("stock service down")
	var seen domain.PharmacyRx
	_, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "collected", ActorID: ph.apt1, At: at,
		Collection: &domain.Collection{Kind: "patient_or_guardian"},
		Dispense:   func(_ context.Context, p domain.PharmacyRx) error { seen = p; return boom }})
	if !errors.Is(err, boom) {
		t.Fatalf("hook error: %v", err)
	}
	if seen.ID != rx.ID || seen.Status != "ready_for_pickup" || len(seen.Items) != 2 || seen.PrescriberFacilityID != f.facA {
		t.Errorf("the hook saw: %+v", seen)
	}
	got, _ := f.st.Get(t.Context(), f.facA, rx.ID)
	if got.Status != "ready_for_pickup" || got.CollectedAt != nil || len(got.History) != 3 {
		t.Errorf("status moved: %+v", got)
	}
	// The hook succeeds on the retry, exactly once.
	calls := 0
	if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "collected", ActorID: ph.apt1, At: at,
		Collection: &domain.Collection{Kind: "patient_or_guardian"}, Dispense: func(context.Context, domain.PharmacyRx) error { calls++; return nil }}); err != nil || calls != 1 {
		t.Errorf("retry: %v calls=%d", err, calls)
	}
}

func TestConcurrentVerifyHasOneWinner(t *testing.T) {
	f := newFixture(t, 2) // two connections: a transaction that also asks the pool for one would deadlock
	ph := f.pharmacies(t)
	rx := f.sendTo(t, ph.p1, at)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		actor := ph.apt1
		if i%2 == 1 {
			actor = ph.apt2
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.st.PharmacyTransition(t.Context(), ph.p1, rx.ID, domain.TransitionInput{To: "preparing", ActorID: actor, At: at})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	wins, conflicts := 0, 0
	for err := range errs {
		var it *domain.InvalidTransitionError
		switch {
		case err == nil:
			wins++
		case errors.As(err, &it):
			conflicts++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if wins != 1 || conflicts != 7 {
		t.Errorf("wins=%d conflicts=%d", wins, conflicts)
	}
	got, _ := f.st.Get(t.Context(), f.facA, rx.ID)
	if len(got.History) != 2 {
		t.Errorf("history: %+v", got.History)
	}
}

func TestPharmacyQueuePagingFiltersAndSearch(t *testing.T) {
	f := newFixture(t, 10)
	ph := f.pharmacies(t)
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, f.sendTo(t, ph.p1, at.Add(time.Duration(i)*time.Hour)).ID)
	}
	var seen []string
	var cur *domain.Cursor
	for pages := 0; pages < 10; pages++ {
		rows, _, err := f.st.PharmacyList(t.Context(), domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: domain.DefaultQueue, Limit: 2, Cursor: cur, Now: at})
		if err != nil {
			t.Fatal(err)
		}
		n := len(rows)
		if n > 2 {
			n = 2
		}
		for _, r := range rows[:n] {
			seen = append(seen, r.ID)
		}
		if len(rows) <= 2 {
			break
		}
		cur = &domain.Cursor{At: rows[1].SentAt, ID: rows[1].ID}
	}
	if len(seen) != 5 {
		t.Fatalf("paged %d rows: %v", len(seen), seen)
	}
	for i := range seen {
		if seen[i] != ids[4-i] {
			t.Errorf("newest first: %v vs %v", seen, ids)
			break
		}
	}
	filter := func(mod func(*domain.PharmacyFilter)) int {
		fl := domain.PharmacyFilter{PharmacyID: ph.p1, Statuses: domain.DefaultQueue, Limit: 50, Now: at}
		mod(&fl)
		rows, _, err := f.st.PharmacyList(t.Context(), fl)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.Q = "SALSA" }); n != 5 {
		t.Errorf("name search: %d", n)
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.Q = "RX-26-000003" }); n != 1 {
		t.Errorf("number search: %d", n)
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.Q = "nobody" }); n != 0 {
		t.Errorf("no match: %d", n)
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.Q = "%" }); n != 0 {
		t.Errorf("a wildcard matches nothing: %d", n)
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.From, fl.To = "2026-12-02", "2026-12-02" }); n != 5 {
		t.Errorf("day filter: %d", n) // Asia/Jakarta: 03:14Z..07:14Z is the 2nd
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.From = "2026-12-03" }); n != 0 {
		t.Errorf("from: %d", n)
	}
	if n := filter(func(fl *domain.PharmacyFilter) { fl.Statuses = []string{"preparing"} }); n != 0 {
		t.Errorf("status: %d", n)
	}
	_ = strings.TrimSpace
}
