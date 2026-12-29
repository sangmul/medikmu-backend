package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func (f fixture) outgoing(adm string) domain.NewReferral {
	return domain.NewReferral{Direction: domain.RefOut, AdmissionID: adm, PatientName: "Aisyah", Age: "4 years", Sex: "F", Reason: "Needs PICU", Urgent: true, Facility: "RSUD Kota Bandung",
		Letter: &domain.Letter{Diagnosis: "Severe dengue", SignedBy: "dr. Rina"}, CreatedBy: f.doc, Now: time.Now()}
}

func TestOutgoingReferralStateMachine(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	a := f.admit(t, 0)
	now := time.Now().Add(time.Minute)
	r, err := f.st.CreateReferral(ctx, f.fac, f.outgoing(a.ID))
	if err != nil || r.Status != domain.RefLetterSent || len(r.Events) != 1 || r.Events[0].Text != "Letter sent to RSUD Kota Bandung" || r.Letter == nil || r.Letter.SignedBy != "dr. Rina" {
		t.Fatalf("create = %+v err=%v", r, err)
	}
	if _, err := f.st.CreateReferral(ctx, f.fac, f.outgoing(a.ID)); !errors.Is(err, domain.ErrReferralOpen) {
		t.Fatalf("second open referral: %v", err)
	}
	if _, err := f.st.Dispatch(ctx, f.fac, r.ID, domain.Ambulance{Driver: "Pak Dedi", Plate: "D 1234 AB"}, now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("ambulance before the hospital accepts: %v", err)
	}
	if _, err := f.st.ReferralArrived(ctx, f.fac, r.ID, "Ns. Wulan", now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("arrived too early: %v", err)
	}
	if _, err := f.st.AddReferralSummary(ctx, f.fac, r.ID, "Admitted to PICU", now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("summary too early: %v", err)
	}
	acc, err := f.st.HospitalAccepts(ctx, f.fac, r.ID, "dr. Hasan, Sp.A", now)
	if err != nil || acc.Status != domain.RefHospitalAccepted || acc.AcceptedBy != "dr. Hasan, Sp.A" || acc.Events[len(acc.Events)-1].Text != "RSUD Kota Bandung accepts, dr. Hasan, Sp.A" {
		t.Fatalf("accepts = %+v err=%v", acc, err)
	}
	if _, err := f.st.HospitalAccepts(ctx, f.fac, r.ID, "x", now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("accept twice: %v", err)
	}
	amb, err := f.st.Dispatch(ctx, f.fac, r.ID, domain.Ambulance{Driver: "Pak Dedi", Plate: "D 1234 AB", Crew: "Ns. Wulan"}, now)
	if err != nil || amb.Status != domain.RefAmbulance || amb.Ambulance == nil || amb.Ambulance.Plate != "D 1234 AB" {
		t.Fatalf("ambulance = %+v err=%v", amb, err)
	}
	if _, err := f.st.CancelReferral(ctx, f.fac, r.ID, now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("cancel with the ambulance on the way: %v", err)
	}
	res, err := f.st.ReferralArrived(ctx, f.fac, r.ID, "Ns. Wulan", now)
	if err != nil || res.Referral.Status != domain.RefArrived || res.Admission == nil || res.Admission.Status != domain.Discharged ||
		res.Admission.DischargeNote != "Referred to RSUD Kota Bandung. Needs PICU" || res.Admission.DischargeToday {
		t.Fatalf("arrived = %+v err=%v", res, err)
	}
	beds, _ := f.st.Beds(ctx, f.fac, domain.BedFilter{})
	if beds[0].Status != domain.StatusCleaning {
		t.Fatalf("bed = %s", beds[0].Status)
	}
	chart, _ := f.st.Chart(ctx, f.fac, a.ID)
	if last := chart.Events[len(chart.Events)-1].Text; last != "Referred to RSUD Kota Bandung. Needs PICU" {
		t.Fatalf("chart event = %q", last)
	}
	sum, err := f.st.AddReferralSummary(ctx, f.fac, r.ID, "Admitted to PICU, stable.", now)
	if err != nil || sum.Summary == nil || sum.Summary.Read {
		t.Fatalf("summary = %+v err=%v", sum, err)
	}
	if _, err := f.st.AddReferralSummary(ctx, f.fac, r.ID, "Again and again", now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("summary twice: %v", err)
	}
	if got, err := f.st.ReadReferralSummary(ctx, f.fac, r.ID); err != nil || !got.Summary.Read {
		t.Fatalf("read = %+v err=%v", got, err)
	}
	// A finished referral lets the stay (if it were open again) be referred anew: the open index covers open statuses only.
	if _, err := f.st.CreateReferral(ctx, f.fac, f.outgoing(a.ID)); err != nil {
		t.Fatalf("a new referral after arrival: %v", err)
	}
}

func TestOpenReferralIsRaceFreeAndCancelFreesIt(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	a := f.admit(t, 0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, open := 0, 0
	var id string
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := f.st.CreateReferral(ctx, f.fac, f.outgoing(a.ID))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
				id = r.ID
			case errors.Is(err, domain.ErrReferralOpen):
				open++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || open != 5 {
		t.Fatalf("ok=%d open=%d", ok, open)
	}
	c, err := f.st.CancelReferral(ctx, f.fac, id, time.Now())
	if err != nil || c.Status != domain.RefCancelled {
		t.Fatalf("cancel = %+v err=%v", c, err)
	}
	if _, err := f.st.CreateReferral(ctx, f.fac, f.outgoing(a.ID)); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
}

func TestArrivedWithoutAStayOrWithADischargedOne(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	now := time.Now()
	n := f.outgoing("")
	r, _ := f.st.CreateReferral(ctx, f.fac, n)
	_, _ = f.st.HospitalAccepts(ctx, f.fac, r.ID, "dr. Hasan", now)
	_, _ = f.st.Dispatch(ctx, f.fac, r.ID, domain.Ambulance{Driver: "Pak Dedi", Plate: "D 1"}, now)
	res, err := f.st.ReferralArrived(ctx, f.fac, r.ID, "Ns. Wulan", now)
	if err != nil || res.Admission != nil || res.Referral.Status != domain.RefArrived {
		t.Fatalf("outpatient referral = %+v err=%v", res, err)
	}
}

func TestIncomingReferralAcceptIsOneTransaction(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	now := time.Now()
	in, err := f.st.CreateReferral(ctx, f.fac, domain.NewReferral{Direction: domain.RefIn, PatientName: "Pak Slamet", Age: "58 years", Sex: "M", Reason: "Chest pain", Urgent: true, Facility: "Puskesmas Cibiru", CreatedBy: f.doc, Now: now})
	if err != nil || in.Status != domain.RefWaiting || in.Checks == nil || in.Checks.Bed || in.Checks.Doctor {
		t.Fatalf("create = %+v err=%v", in, err)
	}
	rec := domain.AdmitRecord{DoctorID: f.doc, DoctorName: "dr. Rina", BedID: f.beds[0].ID, ByName: "Ns. Wulan", Year: 2026, MaxActive: 30, Now: now}
	if _, _, err := f.st.AcceptReferral(ctx, f.fac, in.ID, rec); !errors.Is(err, domain.ErrChecksNotConfirmed) {
		t.Fatalf("accept without checks: %v", err)
	}
	if _, err := f.st.AddReferralSummary(ctx, f.fac, in.ID, "Not an outgoing one", now); !errors.Is(err, domain.ErrReferralNotFound) {
		t.Fatalf("an outgoing action on an incoming referral: %v", err)
	}
	if got, err := f.st.SetReferralChecks(ctx, f.fac, in.ID, domain.RefChecks{Bed: true, Doctor: true}); err != nil || !got.Checks.Bed || !got.Checks.Doctor {
		t.Fatalf("checks = %+v err=%v", got, err)
	}
	// A bed that is taken fails the whole accept and leaves the referral waiting.
	occ := f.admit(t, 0)
	_ = occ
	if _, _, err := f.st.AcceptReferral(ctx, f.fac, in.ID, rec); err == nil {
		t.Fatal("the bed is occupied")
	}
	if cur, _ := f.st.Referral(ctx, f.fac, in.ID); cur.Status != domain.RefWaiting || cur.AdmissionCreatedID != "" {
		t.Fatalf("a failed accept changed the referral: %+v", cur)
	}
	rec.BedID = f.beds[1].ID
	r, adm, err := f.st.AcceptReferral(ctx, f.fac, in.ID, rec)
	if err != nil || r.Status != domain.RefAccepted || r.AdmissionCreatedID != adm.ID || r.Bed != f.beds[1].Name ||
		adm.Source != domain.SourceReferral || adm.SourceRef != in.ID || adm.Diagnosis != "Chest pain" || adm.Name != "Pak Slamet" || adm.Sex != "M" {
		t.Fatalf("accept = %+v %+v err=%v", r, adm, err)
	}
	if _, _, err := f.st.AcceptReferral(ctx, f.fac, in.ID, rec); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("accept twice: %v", err)
	}
	if _, err := f.st.SetReferralChecks(ctx, f.fac, in.ID, domain.RefChecks{}); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("checks after the answer: %v", err)
	}
	if _, err := f.st.DeclineReferral(ctx, f.fac, in.ID, "No bed", now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("decline after accept: %v", err)
	}
}

func TestDeclineAndIsolationAndList(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	now := time.Now()
	in, _ := f.st.CreateReferral(ctx, f.fac, domain.NewReferral{Direction: domain.RefIn, PatientName: "Pak Slamet", Age: "58 years", Sex: "M", Reason: "Chest pain", Facility: "Puskesmas Cibiru", CreatedBy: f.doc, Now: now})
	d, err := f.st.DeclineReferral(ctx, f.fac, in.ID, "No free bed until tomorrow", now)
	if err != nil || d.Status != domain.RefDeclined || d.DeclinedReason != "No free bed until tomorrow" {
		t.Fatalf("decline = %+v err=%v", d, err)
	}
	for name, call := range map[string]func() error{
		"get":     func() error { _, err := f.st.Referral(ctx, f.other, in.ID); return err },
		"decline": func() error { _, err := f.st.DeclineReferral(ctx, f.other, in.ID, "x", now); return err },
		"checks":  func() error { _, err := f.st.SetReferralChecks(ctx, f.other, in.ID, domain.RefChecks{}); return err },
	} {
		if err := call(); !errors.Is(err, domain.ErrReferralNotFound) {
			t.Errorf("%s from another facility: %v", name, err)
		}
	}
	a := f.admit(t, 0)
	_, _ = f.st.CreateReferral(ctx, f.fac, f.outgoing(a.ID))
	tests := []struct {
		name string
		f    domain.ReferralFilter
		want int
	}{
		{"all", domain.ReferralFilter{}, 2},
		{"incoming", domain.ReferralFilter{Direction: domain.RefIn}, 1},
		{"outgoing", domain.ReferralFilter{Direction: domain.RefOut}, 1},
		{"open", domain.ReferralFilter{OpenOnly: true}, 1},
		{"declined", domain.ReferralFilter{Status: domain.RefDeclined}, 1},
		{"by stay", domain.ReferralFilter{AdmissionID: a.ID}, 1},
	}
	for _, tc := range tests {
		tc.f.Limit = 10
		got, _, err := f.st.ListReferrals(ctx, f.fac, tc.f)
		if err != nil || len(got) != tc.want {
			t.Errorf("%s: %d, want %d (err=%v)", tc.name, len(got), tc.want, err)
		}
		for _, r := range got {
			if len(r.Events) == 0 {
				t.Errorf("%s: events missing", tc.name)
			}
		}
	}
	if got, _, _ := f.st.ListReferrals(ctx, f.other, domain.ReferralFilter{Limit: 10}); len(got) != 0 {
		t.Fatalf("another facility lists %d", len(got))
	}
	page, next, _ := f.st.ListReferrals(ctx, f.fac, domain.ReferralFilter{Limit: 1})
	if len(page) != 1 || next == "" {
		t.Fatalf("page = %d next=%q", len(page), next)
	}
}
