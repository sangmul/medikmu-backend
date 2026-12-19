package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func (f fixture) filled(t *testing.T, id string) {
	t.Helper()
	v := func(s string) *string { return &s }
	meds := []domain.HomeMed{{Name: "Paracetamol syrup", Instruction: "5 mL every 8 hours", Qty: ""}}
	if _, err := f.st.SaveDischarge(context.Background(), f.fac, id, domain.DischargeSave{Diagnosis: v("Dengue fever"), Condition: v("Afebrile, eating well"), Done: v("IV fluids"), Advice: v("Rest, drink plenty"), HomeMeds: &meds}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestDischargeSummaryLifecycle(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	a := f.admit(t, 0)
	now := time.Now()
	file, err := f.st.Discharge(ctx, f.fac, a.ID)
	if err != nil || file.Exists || len(file.HomeMeds) != 0 {
		t.Fatalf("no file yet: %+v err=%v", file, err)
	}
	if _, err := f.st.Discharge(ctx, f.other, a.ID); !errors.Is(err, domain.ErrAdmissionNotFound) {
		t.Fatalf("foreign facility: %v", err)
	}
	var inc *domain.DischargeIncompleteError
	if _, err := f.st.SignDischarge(ctx, f.fac, a.ID, "dr. Rina", now); !errors.As(err, &inc) || inc.Field != "diagnosis" {
		t.Fatalf("empty summary: %v", err)
	}
	f.filled(t, a.ID)
	// A nurse sets the quantity only.
	qty := []domain.HomeMed{{Name: "Paracetamol syrup", Instruction: "5 mL every 8 hours", Qty: "1 bottle"}}
	if got, err := f.st.SaveDischarge(ctx, f.fac, a.ID, domain.DischargeSave{HomeMeds: &qty, QtyOnly: true}, now); err != nil || got.HomeMeds[0].Qty != "1 bottle" {
		t.Fatalf("qty only = %+v err=%v", got, err)
	}
	renamed := []domain.HomeMed{{Name: "Ibuprofen", Instruction: "x", Qty: "1"}}
	var ve *domain.ValidationError
	if _, err := f.st.SaveDischarge(ctx, f.fac, a.ID, domain.DischargeSave{HomeMeds: &renamed, QtyOnly: true}, now); !errors.As(err, &ve) {
		t.Fatalf("a nurse renaming a medicine: %v", err)
	}
	signed, err := f.st.SignDischarge(ctx, f.fac, a.ID, "dr. Rina", now)
	if err != nil || signed.Signed == nil || signed.Signed.By != "dr. Rina" {
		t.Fatalf("sign = %+v err=%v", signed, err)
	}
	if _, err := f.st.SignDischarge(ctx, f.fac, a.ID, "dr. Rina", now); !errors.Is(err, domain.ErrAlreadySigned) {
		t.Fatalf("sign twice: %v", err)
	}
	other := "Something else"
	if _, err := f.st.SaveDischarge(ctx, f.fac, a.ID, domain.DischargeSave{Condition: &other}, now); !errors.Is(err, domain.ErrSummarySigned) {
		t.Fatalf("edit after sign: %v", err)
	}
	same := "Afebrile, eating well"
	if _, err := f.st.SaveDischarge(ctx, f.fac, a.ID, domain.DischargeSave{Condition: &same}, now); err != nil {
		t.Fatalf("sending an unchanged field after signing is not a change: %v", err)
	}
	if _, err := f.st.SaveDischarge(ctx, f.fac, a.ID, domain.DischargeSave{HomeMeds: &renamed}, now); !errors.Is(err, domain.ErrSummarySigned) {
		t.Fatalf("doctor changing the medicines after sign: %v", err)
	}
	qty[0].Qty = "2 bottles"
	if got, err := f.st.SaveDischarge(ctx, f.fac, a.ID, domain.DischargeSave{HomeMeds: &qty, QtyOnly: true}, now); err != nil || got.HomeMeds[0].Qty != "2 bottles" {
		t.Fatalf("pharmacy may set the quantity after sign: %+v err=%v", got, err)
	}
}

func TestDischargeStepOrder(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	a := f.admit(t, 0)
	now := time.Now()
	tick := func(step string, on bool) error {
		_, err := f.st.TickStep(ctx, f.fac, a.ID, step, on, "Ns. Wulan", now)
		return err
	}
	if err := tick(domain.StepMedsPrepared, true); !errors.Is(err, domain.ErrSummaryNotSigned) {
		t.Fatalf("meds before signing: %v", err)
	}
	if err := tick(domain.StepExplained, true); !errors.Is(err, domain.ErrSummaryNotSigned) {
		t.Fatalf("explained before signing: %v", err)
	}
	if err := tick(domain.StepBelongings, true); err != nil {
		t.Fatalf("belongings are independent of the signature: %v", err)
	}
	var ve *domain.ValidationError
	if err := tick("teleport", true); !errors.As(err, &ve) {
		t.Fatalf("unknown step: %v", err)
	}
	f.filled(t, a.ID)
	if _, err := f.st.SignDischarge(ctx, f.fac, a.ID, "dr. Rina", now); err != nil {
		t.Fatal(err)
	}
	if err := tick(domain.StepExplained, true); !errors.Is(err, domain.ErrMedsNotPrepared) {
		t.Fatalf("explained before meds: %v", err)
	}
	if err := tick(domain.StepMedsPrepared, true); err != nil {
		t.Fatal(err)
	}
	if err := tick(domain.StepExplained, true); err != nil {
		t.Fatal(err)
	}
	// Unticking the medicines also clears the explanation, and both are on the timeline.
	file, err := f.st.TickStep(ctx, f.fac, a.ID, domain.StepMedsPrepared, false, "Ns. Wulan", now)
	if err != nil || file.MedsPrepared != nil || file.Explained != nil || file.Belongings == nil {
		t.Fatalf("untick = %+v err=%v", file, err)
	}
	chart, _ := f.st.Chart(ctx, f.fac, a.ID)
	var undoneMeds, undoneExplained bool
	for _, e := range chart.Events {
		undoneMeds = undoneMeds || e.Text == "Undone: Medicines for home prepared."
		undoneExplained = undoneExplained || e.Text == "Undone: Nurse explained the medicines."
	}
	if !undoneMeds || !undoneExplained {
		t.Fatalf("events = %+v", chart.Events)
	}
}

func TestLeaveIsAtomicAndListsBlockers(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	loc := time.UTC
	a := f.admit(t, 0)
	now := time.Now()
	var blocked *domain.DischargeBlockedError
	if _, err := f.st.Leave(ctx, f.fac, a.ID, "Ns. Wulan", true, loc, now); !errors.As(err, &blocked) || len(blocked.Blockers) != 4 || blocked.Blockers[0] != "Doctor signed the discharge" {
		t.Fatalf("blockers = %v", err)
	}
	f.filled(t, a.ID)
	_, _ = f.st.SignDischarge(ctx, f.fac, a.ID, "dr. Rina", now)
	_, _ = f.st.TickStep(ctx, f.fac, a.ID, domain.StepMedsPrepared, true, "Ns. Wulan", now)
	_, _ = f.st.TickStep(ctx, f.fac, a.ID, domain.StepExplained, true, "Ns. Wulan", now)
	if _, err := f.st.Leave(ctx, f.fac, a.ID, "Ns. Wulan", false, loc, now); !errors.As(err, &blocked) || len(blocked.Blockers) != 2 || blocked.Blockers[0] != "Bill settled" || blocked.Blockers[1] != "Belongings and wristband returned" {
		t.Fatalf("blockers with an open bill = %v", err)
	}
	// Nothing changed when blocked.
	if cur, _ := f.st.Get(ctx, f.fac, a.ID); cur.Status != domain.Admitted {
		t.Fatalf("blocked leave changed the admission: %+v", cur)
	}
	_, _ = f.st.TickStep(ctx, f.fac, a.ID, domain.StepBelongings, true, "Ns. Wulan", now)
	if _, err := f.st.SetFollowUp(ctx, f.fac, a.ID, domain.FollowUp{At: now.Add(72 * time.Hour), DoctorID: f.doc, Doctor: "dr. Rina", Note: "Check CBC"}, "Ns. Wulan", now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE admissions SET discharge_today = true WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	out, err := f.st.Leave(ctx, f.fac, a.ID, "Ns. Wulan", true, loc, now)
	if err != nil || out.Status != domain.Discharged || out.DischargedAt == nil || out.DischargeToday {
		t.Fatalf("leave = %+v err=%v", out, err)
	}
	if want := "Afebrile, eating well. Control visit " + now.Add(72*time.Hour).In(loc).Format("2006-01-02 15:04") + "."; out.DischargeNote != want {
		t.Fatalf("note = %q, want %q", out.DischargeNote, want)
	}
	beds, _ := f.st.Beds(ctx, f.fac, domain.BedFilter{})
	if beds[0].Status != domain.StatusCleaning {
		t.Fatalf("bed = %s", beds[0].Status)
	}
	file, _ := f.st.Discharge(ctx, f.fac, a.ID)
	if file.Left == nil {
		t.Fatal("the file must record the departure")
	}
	chart, _ := f.st.Chart(ctx, f.fac, a.ID)
	if last := chart.Events[len(chart.Events)-1].Text; last != "Patient left. "+out.DischargeNote {
		t.Fatalf("last event = %q", last)
	}
	if _, err := f.st.Leave(ctx, f.fac, a.ID, "Ns. Wulan", true, loc, now); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Fatalf("leaving twice: %v", err)
	}
	// The freed bed takes nobody until it is cleaned, then the next patient gets it.
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[0].ID, "", 30)); !errors.Is(err, domain.ErrBedCleaning) {
		t.Fatalf("a bed being cleaned: %v", err)
	}
	if _, err := f.st.MarkCleaned(ctx, f.fac, f.beds[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[0].ID, "", 30)); err != nil {
		t.Fatalf("the cleaned bed: %v", err)
	}
}

func TestChargedDaysOnlyGrows(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	a := f.admit(t, 0)
	if err := f.st.SetChargedDays(ctx, f.fac, a.ID, 3); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetChargedDays(ctx, f.fac, a.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetChargedDays(ctx, f.other, a.ID, 9); err != nil {
		t.Fatal(err)
	}
	got, _ := f.st.Get(ctx, f.fac, a.ID)
	if got.ChargedDays != 3 {
		t.Fatalf("charged days = %d, want 3 (no lowering, no change from another facility)", got.ChargedDays)
	}
}
