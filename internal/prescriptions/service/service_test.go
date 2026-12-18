package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/rxtest"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

const (
	facA     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen   = "c0000000-0000-4000-8000-00000000000c"
	patBob   = "c0000000-0000-4000-8000-0000000000bb"
	visKen   = "d0000000-0000-4000-8000-00000000000d"
	visOther = "d0000000-0000-4000-8000-0000000000d2"
	visBob   = "d0000000-0000-4000-8000-0000000000bb"
	visGone  = "d0000000-0000-4000-8000-0000000000d3"
	pharmaID = "f0000000-0000-4000-8000-0000000000f1"
)

var (
	doctor  = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000001", FacilityID: facA, Role: "doctor"}
	doctor2 = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000002", FacilityID: facA, Role: "doctor"}
	nurse   = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000003", FacilityID: facA, Role: "nurse"}
	admin   = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000004", FacilityID: facA, Role: "admin"}
	pharm   = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000005", FacilityID: facA, Role: "pharmacist"}
	doctorB = authctx.Principal{UserID: "10000000-0000-4000-8000-0000000000b1", FacilityID: facB, Role: "doctor"}
	adminB  = authctx.Principal{UserID: "10000000-0000-4000-8000-0000000000b2", FacilityID: facB, Role: "admin"}
)

type env struct {
	svc      *service.Service
	store    *rxtest.Store
	visits   *rxtest.Visits
	signer   *rxtest.Signer
	safety   *rxtest.Safety
	weights  *rxtest.Weights
	pharmacy *rxtest.Pharmacies
	au       *audit.Memory
	clock    *time.Time
	settings *rxtest.Settings
	notifier *rxtest.Notifier
	dispense *rxtest.Dispenser
}

func newEnv(t *testing.T, opts ...service.Option) *env {
	t.Helper()
	patients := rxtest.NewPatients()
	patients.Add(facA, domain.PatientProfile{ID: patKen, FullName: "Salsabila Nur", Sex: "F", BirthDate: "2024-07-14", Allergies: []string{"Penicillin"}}, "RM-000009")
	patients.Add(facB, domain.PatientProfile{ID: patBob, FullName: "Bob", Sex: "M", BirthDate: "1990-01-01"}, "RM-000001")
	visits := rxtest.NewVisits()
	visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: doctor.UserID, Status: "in_room"})
	visits.Add(facA, domain.VisitRef{ID: visOther, PatientID: patBob, DoctorID: doctor.UserID, Status: "in_room"}) // a visit of someone else
	visits.Add(facA, domain.VisitRef{ID: visGone, PatientID: patKen, DoctorID: doctor.UserID, Status: "cancelled"})
	visits.Add(facB, domain.VisitRef{ID: visBob, PatientID: patBob, DoctorID: doctorB.UserID, Status: "in_room"})
	st := rxtest.NewStore(patients)
	st.People[doctor.UserID], st.People[doctor2.UserID] = "dr. Anindya Prameswari, Sp.A", "dr. Budi"
	e := &env{store: st, visits: visits, signer: rxtest.NewSigner(), safety: &rxtest.Safety{}, weights: &rxtest.Weights{ByPatient: map[string]float64{patKen: 11.8}},
		pharmacy: &rxtest.Pharmacies{Names: map[string]string{pharmaID: "Apotek Klinik Sehat Bersama"}}, au: &audit.Memory{},
		settings: &rxtest.Settings{Required: map[string]bool{}}, notifier: &rxtest.Notifier{}, dispense: &rxtest.Dispenser{}}
	st.Facilities[facA] = "Klinik Sehat Bersama"
	st.PaymentTypes[patKen] = "bpjs"
	clock := time.Date(2026, 12, 2, 3, 14, 0, 0, time.UTC)
	e.clock = &clock
	all := append([]service.Option{service.WithClock(func() time.Time { return *e.clock }), service.WithSigner(e.signer), service.WithWeights(e.weights),
		service.WithPharmacies(e.pharmacy), service.WithSafety(e.safety),
		service.WithPharmacyStore(st), service.WithSettings(e.settings), service.WithNotifier(e.notifier), service.WithDispenser(e.dispense)}, opts...)
	e.svc = service.New(st, e.au, visits, patients, all...)
	return e
}

func intp(n int) *int { return &n }

func syrup() domain.Item {
	return domain.Item{MedicineCode: "PARACETAMOL_SYR_120", Name: "Paracetamol syrup", Strength: "120 mg / 5 mL", Dose: "5 mL", Frequency: "3 times a day, after meals",
		DosesPerDay: intp(3), Duration: "3 days", Quantity: "1 bottle (60 mL)", Instructions: "Give only if fever is above 38 C."}
}

func powder() domain.Item {
	return domain.Item{Name: "Compound powder packets", Strength: "3 ingredients", Dose: "1 packet", Frequency: "3 times a day, after meals", DosesPerDay: intp(3),
		Duration: "3 days", Quantity: "10 packets", QuantityCount: intp(10), Instructions: "Mix one packet with a little water.",
		Compound: &domain.Compound{Form: "powder_packets", Ingredients: []domain.Ingredient{
			{AgentCode: "PARACETAMOL", Name: "Paracetamol", Amount: "120"}, {AgentCode: "AMBROXOL", Name: "Ambroxol", Amount: "5"}, {Name: "Chlorpheniramine (CTM)", Amount: "1"}}}}
}

func draftIn() domain.DraftInput {
	return domain.DraftInput{PatientID: patKen, VisitID: visKen, Items: []domain.Item{syrup(), powder()}}
}

func (e *env) draft(t *testing.T, who authctx.Principal) domain.Prescription {
	t.Helper()
	p, err := e.svc.Create(t.Context(), who, draftIn())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return p
}

func paper() service.SignRequest {
	return service.SignRequest{DestinationKind: "paper", SigningPin: "482916"}
}

func fields(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want validation error, got %v", err)
	}
	return ve.Fields
}

func lastAudit(e *env) audit.Entry { return e.au.Entries[len(e.au.Entries)-1] }

func TestDraftLifecycle(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	if p.Status != "draft" || p.Number != "" || p.SignedAt != nil || len(p.Items) != 2 || p.Items[0].ID == "" || p.Patient.FullName != "Salsabila Nur" ||
		p.Patient.MRN != "RM-000009" || p.Doctor.FullName != "dr. Anindya Prameswari, Sp.A" || p.VisitID != visKen {
		t.Fatalf("draft: %+v", p)
	}
	if p.WeightKg == nil || *p.WeightKg != 11.8 || p.WeightSource != "measured" {
		t.Errorf("weight defaults to the latest measured one: %v %q", p.WeightKg, p.WeightSource)
	}
	if a := lastAudit(e); a.Action != "rx.create" || a.ResourceID != p.ID || a.PatientID != patKen || a.FacilityID != facA || a.ActorID != doctor.UserID {
		t.Errorf("audit: %+v", a)
	}

	// Update replaces the lines, the weight and the visit.
	kg := 12.04
	in := domain.DraftInput{Items: []domain.Item{syrup()}, WeightKg: &kg, WeightSource: "manual"}
	u, err := e.svc.Update(t.Context(), doctor, p.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Items) != 1 || u.VisitID != "" || *u.WeightKg != 12.0 || u.WeightSource != "manual" || u.Patient.ID != patKen {
		t.Errorf("updated: %+v", u)
	}
	if a := lastAudit(e); a.Action != "rx.update" || a.ResourceID != p.ID {
		t.Errorf("update audit: %+v", a)
	}

	// Another doctor does not even see the draft; an admin neither.
	for _, who := range []authctx.Principal{doctor2, admin} {
		if _, err := e.svc.Get(t.Context(), who, p.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s reads another's draft: %v", who.Role, err)
		}
	}
	if err := e.svc.Delete(t.Context(), doctor2, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other doctor deletes: %v", err)
	}

	if err := e.svc.Delete(t.Context(), doctor, p.ID); err != nil {
		t.Fatal(err)
	}
	if a := lastAudit(e); a.Action != "rx.delete" || a.ResourceID != p.ID {
		t.Errorf("delete audit: %+v", a)
	}
	if _, err := e.svc.Get(t.Context(), doctor, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("deleted: %v", err)
	}
}

func TestSignedIsImmutable(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	if _, err := e.svc.Sign(t.Context(), doctor, p.ID, paper()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Update(t.Context(), doctor, p.ID, draftIn()); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("update: %v", err)
	}
	if err := e.svc.Delete(t.Context(), doctor, p.ID); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("delete: %v", err)
	}
	if _, err := e.svc.Sign(t.Context(), doctor, p.ID, paper()); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("sign twice: %v", err)
	}
	// A signed prescription is readable by any doctor of the facility, and by an admin; the author is still the only editor.
	for _, who := range []authctx.Principal{doctor2, admin} {
		if _, err := e.svc.Get(t.Context(), who, p.ID); err != nil {
			t.Errorf("%s reads signed: %v", who.Role, err)
		}
	}
	if _, err := e.svc.Update(t.Context(), doctor2, p.ID, draftIn()); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("other doctor edits: %v", err)
	}
}

func TestRoles(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	for _, who := range []authctx.Principal{nurse, pharm, admin} {
		if _, err := e.svc.Create(t.Context(), who, draftIn()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s creates: %v", who.Role, err)
		}
		if _, err := e.svc.Update(t.Context(), who, p.ID, draftIn()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s updates: %v", who.Role, err)
		}
		if err := e.svc.Delete(t.Context(), who, p.ID); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s deletes: %v", who.Role, err)
		}
		if _, err := e.svc.Sign(t.Context(), who, p.ID, paper()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s signs: %v", who.Role, err)
		}
	}
	for _, who := range []authctx.Principal{nurse, pharm} {
		if _, err := e.svc.Get(t.Context(), who, p.ID); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s reads: %v", who.Role, err)
		}
		if _, err := e.svc.List(t.Context(), who, domain.ListFilter{}, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s lists: %v", who.Role, err)
		}
		if _, err := e.svc.Void(t.Context(), who, p.ID, "x"); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s voids: %v", who.Role, err)
		}
	}
	for _, who := range []authctx.Principal{nurse, pharm, admin} {
		if _, err := e.svc.Medications(t.Context(), who, patKen); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s reads medications: %v", who.Role, err)
		}
	}
	if _, err := e.svc.Create(t.Context(), authctx.Principal{UserID: doctor.UserID, Role: "doctor"}, draftIn()); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
}

func TestFacilityIsolation(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	if _, err := e.svc.Sign(t.Context(), doctor, p.ID, paper()); err != nil {
		t.Fatal(err)
	}
	// Another facility's patient and visit are 404 for a doctor of facility A.
	for name, in := range map[string]domain.DraftInput{
		"patient": {PatientID: patBob, Items: []domain.Item{syrup()}},
		"visit":   {PatientID: patKen, VisitID: visBob, Items: []domain.Item{syrup()}},
	} {
		if _, err := e.svc.Create(t.Context(), doctor, in); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s of another facility: %v", name, err)
		}
	}
	// The prescription of facility A is 404 for facility B whatever the role, and never listed there.
	if _, err := e.svc.Get(t.Context(), doctorB, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := e.svc.Void(t.Context(), adminB, p.ID, "x"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("void: %v", err)
	}
	if _, err := e.svc.Sign(t.Context(), doctorB, p.ID, paper()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("sign: %v", err)
	}
	page, err := e.svc.List(t.Context(), adminB, domain.ListFilter{}, "")
	if err != nil || len(page.Rows) != 0 {
		t.Errorf("list: %v %v", page.Rows, err)
	}
	if _, err := e.svc.Medications(t.Context(), doctorB, patKen); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("medications of another facility's patient: %v", err)
	}
	if ids, _ := e.svc.PrescriptionIDsForVisit(t.Context(), facB, visKen); len(ids) != 0 {
		t.Errorf("visit ids leak: %v", ids)
	}
}

func TestValidation(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("x", 200)
	bad := func(mut func(*domain.DraftInput)) map[string]string {
		in := draftIn()
		mut(&in)
		_, err := e.svc.Create(t.Context(), doctor, in)
		return fields(t, err)
	}
	cases := []struct {
		name string
		mut  func(*domain.DraftInput)
		key  string
	}{
		{"no items", func(in *domain.DraftInput) { in.Items = nil }, "items"},
		{"21 items", func(in *domain.DraftInput) { in.Items = slices.Repeat([]domain.Item{syrup()}, 21) }, "items"},
		{"dose required", func(in *domain.DraftInput) { in.Items[0].Dose = " " }, "items[0].dose"},
		{"name required", func(in *domain.DraftInput) { in.Items[1].Name = "" }, "items[1].name"},
		{"frequency required", func(in *domain.DraftInput) { in.Items[0].Frequency = "" }, "items[0].frequency"},
		{"duration required", func(in *domain.DraftInput) { in.Items[0].Duration = "" }, "items[0].duration"},
		{"name too long", func(in *domain.DraftInput) { in.Items[0].Name = long }, "items[0].name"},
		{"bad medicine code", func(in *domain.DraftInput) { in.Items[0].MedicineCode = "para cetamol" }, "items[0].medicine_code"},
		{"doses per day", func(in *domain.DraftInput) { in.Items[0].DosesPerDay = intp(0) }, "items[0].doses_per_day"},
		{"quantity count", func(in *domain.DraftInput) { in.Items[1].QuantityCount = intp(-1) }, "items[1].quantity_count"},
		{"no ingredients", func(in *domain.DraftInput) { in.Items[1].Compound.Ingredients = nil }, "items[1].compound.ingredients"},
		{"13 ingredients", func(in *domain.DraftInput) {
			in.Items[1].Compound.Ingredients = slices.Repeat([]domain.Ingredient{{Name: "A", Amount: "1"}}, 13)
		}, "items[1].compound.ingredients"},
		{"bad form", func(in *domain.DraftInput) { in.Items[1].Compound.Form = "tablet" }, "items[1].compound.form"},
		{"zero amount", func(in *domain.DraftInput) { in.Items[1].Compound.Ingredients[0].Amount = "0" }, "items[1].compound.ingredients[0].amount"},
		{"negative amount", func(in *domain.DraftInput) { in.Items[1].Compound.Ingredients[0].Amount = "-5" }, "items[1].compound.ingredients[0].amount"},
		{"amount text", func(in *domain.DraftInput) { in.Items[1].Compound.Ingredients[1].Amount = "abc" }, "items[1].compound.ingredients[1].amount"},
		{"amount exponent", func(in *domain.DraftInput) { in.Items[1].Compound.Ingredients[1].Amount = "1e9" }, "items[1].compound.ingredients[1].amount"},
		{"ingredient name", func(in *domain.DraftInput) { in.Items[1].Compound.Ingredients[2].Name = "" }, "items[1].compound.ingredients[2].name"},
		{"percent over 100", func(in *domain.DraftInput) {
			in.Items[1].Compound.Form = "ointment_or_cream"
			in.Items[1].Compound.Ingredients[0].Amount = "120"
		}, "items[1].compound.ingredients[0].amount"},
		{"weight range", func(in *domain.DraftInput) { kg := 900.0; in.WeightKg, in.WeightSource = &kg, "manual" }, "weight_kg"},
		{"weight source", func(in *domain.DraftInput) { kg := 12.0; in.WeightKg = &kg }, "weight_source"},
		{"patient id", func(in *domain.DraftInput) { in.PatientID = "not-a-uuid" }, "patient_id"},
		{"patient required", func(in *domain.DraftInput) { in.PatientID = "" }, "patient_id"},
		{"visit id", func(in *domain.DraftInput) { in.VisitID = "nope" }, "visit_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if f := bad(c.mut); f[c.key] == "" {
				t.Errorf("want an error on %q, got %v", c.key, f)
			}
		})
	}
	// Several problems are all reported at once.
	f := bad(func(in *domain.DraftInput) { in.Items[0].Dose = ""; in.Items[1].Compound.Ingredients = nil })
	if f["items[0].dose"] != "required" || f["items[1].compound.ingredients"] != "add at least one ingredient" {
		t.Errorf("fields: %v", f)
	}
	// Valid edge: 20 lines, 12 ingredients, decimal comma, a percent of 100.
	in := draftIn()
	in.Items = slices.Repeat([]domain.Item{syrup()}, 20)
	if _, err := e.svc.Create(t.Context(), doctor, in); err != nil {
		t.Errorf("20 lines: %v", err)
	}
	in = draftIn()
	in.Items[1].Compound.Ingredients = slices.Repeat([]domain.Ingredient{{Name: "A", Amount: "2,5"}}, 12)
	if _, err := e.svc.Create(t.Context(), doctor, in); err != nil {
		t.Errorf("12 ingredients: %v", err)
	}
	if len(e.au.Entries) != 2 {
		t.Errorf("only the two successful creates are audited, got %d rows", len(e.au.Entries))
	}
}

func TestVisitRules(t *testing.T) {
	e := newEnv(t)
	in := draftIn()
	in.VisitID = visOther
	if _, err := e.svc.Create(t.Context(), doctor, in); fields(t, err)["visit_id"] == "" {
		t.Errorf("a visit of another patient: %v", err)
	}
	in.VisitID = visGone
	if _, err := e.svc.Create(t.Context(), doctor, in); !errors.Is(err, domain.ErrVisitClosed) {
		t.Errorf("cancelled visit: %v", err)
	}
	// A visit-less prescription (telephone repeat) is fine.
	in.VisitID = ""
	if _, err := e.svc.Create(t.Context(), doctor, in); err != nil {
		t.Errorf("no visit: %v", err)
	}
	// The patient of a draft cannot be changed on update.
	p := e.draft(t, doctor)
	upd := draftIn()
	upd.PatientID = patBob
	if _, err := e.svc.Update(t.Context(), doctor, p.ID, upd); fields(t, err)["patient_id"] == "" {
		t.Errorf("patient change: %v", err)
	}
}

func TestWeightDefaults(t *testing.T) {
	e := newEnv(t)
	// A given weight wins over the measured one and is rounded to one decimal.
	kg := 13.26
	in := draftIn()
	in.WeightKg, in.WeightSource = &kg, "estimated"
	p, err := e.svc.Create(t.Context(), doctor, in)
	if err != nil || *p.WeightKg != 13.3 || p.WeightSource != "estimated" {
		t.Fatalf("given weight: %+v %v", p, err)
	}
	// Without measured weight the prescription has none.
	delete(e.weights.ByPatient, patKen)
	p, err = e.svc.Create(t.Context(), doctor, draftIn())
	if err != nil || p.WeightKg != nil || p.WeightSource != "" {
		t.Fatalf("no weight: %+v %v", p, err)
	}
	// A source without a weight means nothing and is dropped.
	in = draftIn()
	in.WeightSource = "manual"
	p, err = e.svc.Create(t.Context(), doctor, in)
	if err != nil || p.WeightSource != "" {
		t.Fatalf("source alone: %+v %v", p, err)
	}
}

func TestSignPaperAndPharmacy(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	e.signer.AddToken("sgn_token0001")
	got, err := e.svc.Sign(t.Context(), doctor, p.ID, service.SignRequest{DestinationKind: "paper", SigningToken: "sgn_token0001", CompleteVisit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Number != "RX-26-000001" || got.Status != "signed" || got.Destination.Kind != "paper" || !got.SignedAt.Equal(*e.clock) || len(got.Issues) != 0 {
		t.Fatalf("signed: %+v", got)
	}
	if e.visits.Status(visKen) != "done" {
		t.Errorf("complete_visit must complete the visit through the visits port: %s %v", e.visits.Status(visKen), e.visits.Calls)
	}
	// The single-use token is spent.
	if err := e.signer.Authorize(t.Context(), doctor.UserID, "", "sgn_token0001"); !errors.Is(err, domain.ErrInvalidPin) {
		t.Errorf("token reuse: %v", err)
	}
	read, _ := e.svc.Get(t.Context(), doctor, p.ID)
	if read.Status != "signed" || read.Number != got.Number || read.SignedAt == nil || len(read.History) != 1 || read.History[0].Status != "signed" {
		t.Errorf("read back: %+v", read)
	}

	// To a pharmacy: status sent_to_pharmacy, number 2, two audit rows (sign and send).
	q := e.draft(t, doctor)
	before := len(e.au.Entries)
	got, err = e.svc.Sign(t.Context(), doctor, q.ID, service.SignRequest{DestinationKind: "pharmacy", PharmacyID: pharmaID, SigningPin: "482916"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Number != "RX-26-000002" || got.Status != "sent_to_pharmacy" || got.Destination.PharmacyName != "Apotek Klinik Sehat Bersama" || got.Destination.PharmacyID != pharmaID {
		t.Fatalf("sent: %+v", got)
	}
	rows := e.au.Entries[before:]
	if len(rows) != 2 || rows[0].Action != "rx.sign" || rows[1].Action != "rx.send" {
		t.Fatalf("audit rows: %+v", rows)
	}
	for _, r := range rows {
		if r.ResourceID != q.ID || r.PatientID != patKen || r.FacilityID != facA || r.ActorID != doctor.UserID {
			t.Errorf("audit row: %+v", r)
		}
	}
	list, _ := e.svc.List(t.Context(), doctor, domain.ListFilter{}, "sent_to_pharmacy")
	if len(list.Rows) != 1 || list.Rows[0].DestinationName != "Apotek Klinik Sehat Bersama" || list.Rows[0].ItemsSummary != "Paracetamol syrup, Compound powder packets" {
		t.Errorf("list: %+v", list.Rows)
	}
}

func TestSignChecks(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	sign := func(req service.SignRequest) error { _, err := e.svc.Sign(t.Context(), doctor, p.ID, req); return err }

	if f := fields(t, sign(service.SignRequest{DestinationKind: "fax", SigningPin: "482916"})); f["destination.kind"] == "" {
		t.Errorf("kind: %v", f)
	}
	if f := fields(t, sign(service.SignRequest{DestinationKind: "pharmacy", SigningPin: "482916"})); f["destination.pharmacy_id"] != "required" {
		t.Errorf("pharmacy id: %v", f)
	}
	if err := sign(service.SignRequest{DestinationKind: "pharmacy", PharmacyID: "d2e3f4a5-b6c7-4d8e-9f0a-1b2c3d4e5f6a", SigningPin: "482916"}); !errors.Is(err, domain.ErrPharmacyNotFound) {
		t.Errorf("unknown pharmacy: %v", err)
	}
	if err := sign(service.SignRequest{DestinationKind: "paper"}); !errors.Is(err, domain.ErrInvalidPin) {
		t.Errorf("no pin: %v", err)
	}
	if err := sign(service.SignRequest{DestinationKind: "paper", SigningPin: "000000"}); !errors.Is(err, domain.ErrInvalidPin) {
		t.Errorf("wrong pin: %v", err)
	}
	e.signer.Err = &domain.SigningLockedError{RetryAfter: time.Minute}
	var locked *domain.SigningLockedError
	if err := sign(paper()); !errors.As(err, &locked) {
		t.Errorf("locked: %v", err)
	}
	e.signer.Err = domain.ErrPinNotSet
	if err := sign(paper()); !errors.Is(err, domain.ErrPinNotSet) {
		t.Errorf("pin not set: %v", err)
	}
	e.signer.Err = nil
	// A prescription without a visit cannot complete one.
	free, err := e.svc.Create(t.Context(), doctor, domain.DraftInput{PatientID: patKen, Items: []domain.Item{syrup()}})
	if err != nil {
		t.Fatal(err)
	}
	req := paper()
	req.CompleteVisit = true
	if _, err := e.svc.Sign(t.Context(), doctor, free.ID, req); fields(t, err)["complete_visit"] == "" {
		t.Errorf("complete_visit without a visit: %v", err)
	}
	// Nothing above signed the prescription or burned a PIN.
	read, _ := e.svc.Get(t.Context(), doctor, p.ID)
	if read.Status != "draft" {
		t.Errorf("status %s", read.Status)
	}
	for _, a := range e.au.Entries {
		if a.Action == "rx.sign" || a.Action == "rx.send" {
			t.Errorf("a refused signature must not be audited as signed: %+v", a)
		}
	}
	// Without a signer, signing is closed (fail closed), not open.
	closed := newEnv(t)
	closedSvc := service.New(closed.store, closed.au, closed.visits, rxtestPatients(closed))
	cp := closed.draft(t, doctor)
	if _, err := closedSvc.Sign(t.Context(), doctor, cp.ID, paper()); !errors.Is(err, domain.ErrSigningDown) {
		t.Errorf("no signer: %v", err)
	}
	// Without a pharmacy directory nothing can be sent.
	noDir := service.New(closed.store, closed.au, closed.visits, rxtestPatients(closed), service.WithSigner(closed.signer))
	if _, err := noDir.Sign(t.Context(), doctor, cp.ID, service.SignRequest{DestinationKind: "pharmacy", PharmacyID: pharmaID, SigningPin: "482916"}); !errors.Is(err, domain.ErrPharmacyNotFound) {
		t.Errorf("no directory: %v", err)
	}
}

func rxtestPatients(e *env) domain.Patients {
	p := rxtest.NewPatients()
	p.Add(facA, domain.PatientProfile{ID: patKen, FullName: "Salsabila Nur", BirthDate: "2024-07-14"}, "RM-000009")
	return p
}

func TestSafetyStopBlocksAndKeepsTheToken(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	e.signer.AddToken("sgn_token0002")
	e.safety.Issues = []domain.SafetyIssue{
		{ItemIndex: 0, Level: "stop", Code: "penicillin_allergy", Message: "Amoxicillin syrup is a penicillin-class medicine and the patient is allergic."},
		{ItemIndex: 1, Level: "warning", Code: "dose_high", Message: "Check the dose."}}
	_, err := e.svc.Sign(t.Context(), doctor, p.ID, service.SignRequest{DestinationKind: "paper", SigningToken: "sgn_token0002"})
	var sf *domain.SafetyFailedError
	if !errors.As(err, &sf) || len(sf.Issues) != 1 || sf.Issues[0].Code != "penicillin_allergy" {
		t.Fatalf("want safety failure with the stop issue only, got %v", err)
	}
	if !e.signer.Tokens["sgn_token0002"] {
		t.Error("a refused request must not spend the single-use token")
	}
	if read, _ := e.svc.Get(t.Context(), doctor, p.ID); read.Status != "draft" {
		t.Errorf("status %s", read.Status)
	}
	if len(e.safety.Seen) != 1 || e.safety.Seen[0].FacilityID != facA || len(e.safety.Seen[0].Items) != 2 || e.safety.Seen[0].Patient.Allergies[0] != "Penicillin" {
		t.Errorf("the checker sees the patient and the lines: %+v", e.safety.Seen)
	}
	// Warnings do not block and travel with the result.
	e.safety.Issues = []domain.SafetyIssue{{ItemIndex: 1, Level: "warning", Code: "dose_high", Message: "Check the dose."}}
	got, err := e.svc.Sign(t.Context(), doctor, p.ID, service.SignRequest{DestinationKind: "paper", SigningToken: "sgn_token0002"})
	if err != nil || len(got.Issues) != 1 {
		t.Fatalf("warning only: %+v %v", got, err)
	}
}

func TestCompleteVisitFailureKeepsTheSignature(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	e.visits.CompleteErr = errors.New("appointments down")
	req := paper()
	req.CompleteVisit = true
	got, err := e.svc.Sign(t.Context(), doctor, p.ID, req)
	if !errors.Is(err, domain.ErrVisitNotComplete) || got.Number == "" {
		t.Fatalf("got %+v %v", got, err)
	}
	if read, _ := e.svc.Get(t.Context(), doctor, p.ID); read.Status != "signed" {
		t.Errorf("the signature is never rolled back: %s", read.Status)
	}
}

func TestSignRefusesADraftEditedMeanwhile(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	// The store sees a different updated_at than the one the signature was prepared on.
	e.clock = ptr(e.clock.Add(time.Minute))
	if _, err := e.svc.Update(t.Context(), doctor, p.ID, draftIn()); err != nil {
		t.Fatal(err)
	}
	stale := domain.SignInput{ActorID: doctor.UserID, Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: *e.clock, ExpectedUpdatedAt: p.UpdatedAt}
	if _, err := e.store.Sign(t.Context(), facA, p.ID, stale); !errors.Is(err, domain.ErrChanged) {
		t.Errorf("stale signature: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestVoid(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	if _, err := e.svc.Void(t.Context(), doctor, p.ID, "Wrong dose"); !errors.Is(err, domain.ErrNotSigned) {
		t.Errorf("void a draft: %v", err)
	}
	if _, err := e.svc.Sign(t.Context(), doctor, p.ID, paper()); err != nil {
		t.Fatal(err)
	}
	if f := fields(t, errOnly(e.svc.Void(t.Context(), doctor, p.ID, " "))); f["reason"] == "" {
		t.Errorf("reason required: %v", f)
	}
	if _, err := e.svc.Void(t.Context(), doctor2, p.ID, "Wrong dose"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("another doctor: %v", err)
	}
	before := len(e.au.Entries)
	v, err := e.svc.Void(t.Context(), doctor, p.ID, "Wrong dose written")
	if err != nil || v.Status != "void" || v.VoidedAt == nil || v.VoidReason != "Wrong dose written" || len(v.History) != 2 || v.History[1].Status != "void" {
		t.Fatalf("void: %+v %v", v, err)
	}
	if a := lastAudit(e); a.Action != "rx.void" || a.ResourceID != p.ID || len(e.au.Entries) != before+1 {
		t.Errorf("audit: %+v", a)
	} else if _, leaked := a.Metadata["reason"]; leaked {
		t.Errorf("the reason must not be in the audit row: %v", a.Metadata)
	}
	// Voiding again changes nothing and writes nothing.
	if v2, err := e.svc.Void(t.Context(), doctor, p.ID, "again"); err != nil || v2.Status != "void" || len(e.au.Entries) != before+1 {
		t.Errorf("void twice: %v %v", v2.Status, err)
	}

	// An admin may void any signed prescription of the facility; states the pharmacy owns are refused.
	for _, c := range []struct {
		status string
		want   error
	}{{"preparing", domain.ErrInPreparation}, {"ready_for_pickup", domain.ErrInPreparation}, {"collected", domain.ErrCollected}, {"returned_to_doctor", nil}, {"sent_to_pharmacy", nil}} {
		q := e.draft(t, doctor)
		if _, err := e.svc.Sign(t.Context(), doctor, q.ID, paper()); err != nil {
			t.Fatal(err)
		}
		e.store.SetStatus(q.ID, c.status)
		_, err := e.svc.Void(t.Context(), admin, q.ID, "Cancelled by admin")
		if !errors.Is(err, c.want) {
			t.Errorf("void from %s: got %v, want %v", c.status, err, c.want)
		}
	}
}

func errOnly(_ domain.Prescription, err error) error { return err }

func TestListScopeAndPaging(t *testing.T) {
	e := newEnv(t)
	var mine []string
	for i := range 3 {
		*e.clock = e.clock.Add(time.Minute)
		p := e.draft(t, doctor)
		if i < 2 {
			if _, err := e.svc.Sign(t.Context(), doctor, p.ID, paper()); err != nil {
				t.Fatal(err)
			}
		}
		mine = append(mine, p.ID)
	}
	*e.clock = e.clock.Add(time.Minute)
	other := e.draft(t, doctor2)
	if _, err := e.svc.Sign(t.Context(), doctor2, other.ID, paper()); err != nil {
		t.Fatal(err)
	}
	*e.clock = e.clock.Add(time.Minute)
	e.draft(t, doctor2) // doctor2's own draft

	ids := func(p service.Page) []string {
		var out []string
		for _, r := range p.Rows {
			out = append(out, r.ID)
		}
		return out
	}
	mineList, err := e.svc.List(t.Context(), doctor, domain.ListFilter{}, "")
	if err != nil || !slices.Equal(ids(mineList), []string{mine[2], mine[1], mine[0]}) {
		t.Errorf("a doctor lists their own, newest first: %v %v", ids(mineList), err)
	}
	all, err := e.svc.List(t.Context(), admin, domain.ListFilter{}, "")
	if err != nil || len(all.Rows) != 3 || slices.Contains(ids(all), mine[2]) {
		t.Errorf("an admin lists the facility's, not the drafts of doctors: %v %v", ids(all), err)
	}
	signed, _ := e.svc.List(t.Context(), doctor, domain.ListFilter{}, "signed, void")
	if len(signed.Rows) != 2 {
		t.Errorf("status filter: %v", ids(signed))
	}
	if a := lastAudit(e); a.Action != "rx.list" || a.Metadata["count"] != 2 {
		t.Errorf("list audit: %+v", a)
	}
	page1, _ := e.svc.List(t.Context(), doctor, domain.ListFilter{Limit: 2}, "")
	if len(page1.Rows) != 2 || page1.Next == nil {
		t.Fatalf("page 1: %v", ids(page1))
	}
	page2, _ := e.svc.List(t.Context(), doctor, domain.ListFilter{Limit: 2, Cursor: page1.Next}, "")
	if !slices.Equal(ids(page2), []string{mine[0]}) || page2.Next != nil {
		t.Errorf("page 2: %v", ids(page2))
	}
	for name, f := range map[string]domain.ListFilter{"patient": {PatientID: "x"}, "from": {From: "2026-13-01"}, "range": {From: "2026-12-05", To: "2026-12-01"}, "limit": {Limit: 101}} {
		if _, err := e.svc.List(t.Context(), doctor, f, ""); len(fields(t, err)) == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := e.svc.List(t.Context(), doctor, domain.ListFilter{}, "signed,bogus"); fields(t, err)["status"] == "" {
		t.Errorf("status: %v", err)
	}
	if byPatient, _ := e.svc.List(t.Context(), doctor, domain.ListFilter{PatientID: patBob}, ""); len(byPatient.Rows) != 0 {
		t.Errorf("patient filter: %v", ids(byPatient))
	}
}

func TestMedications(t *testing.T) {
	e := newEnv(t)
	sign := func(who authctx.Principal, items ...domain.Item) string {
		p, err := e.svc.Create(t.Context(), who, domain.DraftInput{PatientID: patKen, Items: items})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Sign(t.Context(), who, p.ID, paper()); err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	asNeeded := domain.Item{Name: "Salbutamol inhaler", Dose: "2 puffs", Frequency: "When wheezing", Duration: "As needed"}
	// 62 days ago, 43 days ago, yesterday (void) and today, plus a draft: the draft and the void one must not show.
	*e.clock = time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC)
	oldest := sign(doctor, syrup())
	*e.clock = time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)
	older := sign(doctor, domain.Item{Name: "Cetirizine tablet", Strength: "10 mg", Dose: "1 tablet", Frequency: "Once a day", Duration: "2 weeks"})
	*e.clock = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	voided := sign(doctor, domain.Item{Name: "Wrong drug", Dose: "1", Frequency: "Once", Duration: "1 day"})
	if _, err := e.svc.Void(t.Context(), doctor, voided, "Wrong drug"); err != nil {
		t.Fatal(err)
	}
	*e.clock = time.Date(2026, 12, 2, 3, 14, 0, 0, time.UTC)
	newest := sign(doctor2, syrup(), asNeeded)
	if _, err := e.svc.Create(t.Context(), doctor, draftIn()); err != nil { // a draft
		t.Fatal(err)
	}
	got, err := e.svc.Medications(t.Context(), doctor, patKen)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.Medicine{
		{Name: "Paracetamol syrup", Strength: "120 mg / 5 mL", Detail: "5 mL, 3 times a day, after meals", Since: "2026-12-02", EndsOn: "2026-12-05", Badge: "new", PrescriptionID: newest},
		{Name: "Salbutamol inhaler", Detail: "2 puffs, When wheezing", Since: "2026-12-02", Badge: "new", PrescriptionID: newest},
		{Name: "Cetirizine tablet", Strength: "10 mg", Detail: "1 tablet, Once a day", Since: "2026-10-20", EndsOn: "2026-11-03", Badge: "active", PrescriptionID: older},
		{Name: "Paracetamol syrup", Strength: "120 mg / 5 mL", Detail: "5 mL, 3 times a day, after meals", Since: "2026-10-01", EndsOn: "2026-10-04", Badge: "active", PrescriptionID: oldest},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d medicines: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("medicine %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
	if a := lastAudit(e); a.Action != "medication.read" || a.PatientID != patKen || a.FacilityID != facA {
		t.Errorf("audit: %+v", a)
	}
	// Later the first October prescription (96 days old) has dropped out of the 90 days, and what is left is no longer
	// "new": the as-needed line says so.
	*e.clock = time.Date(2027, 1, 5, 3, 0, 0, 0, time.UTC)
	got, _ = e.svc.Medications(t.Context(), doctor, patKen)
	if len(got) != 3 || got[0].Badge != "active" || got[1].Badge != "as_needed" || got[2].Name != "Cetirizine tablet" {
		t.Errorf("later: %+v", got)
	}
	*e.clock = time.Date(2027, 3, 20, 3, 0, 0, 0, time.UTC)
	if got, _ = e.svc.Medications(t.Context(), doctor, patKen); len(got) != 0 {
		t.Errorf("after 90 days: %+v", got)
	}
}

func TestPrescriptionIDsForVisitSkipDraftAndVoid(t *testing.T) {
	e := newEnv(t)
	draft := e.draft(t, doctor)
	signed := e.draft(t, doctor)
	if _, err := e.svc.Sign(t.Context(), doctor, signed.ID, paper()); err != nil {
		t.Fatal(err)
	}
	voided := e.draft(t, doctor)
	if _, err := e.svc.Sign(t.Context(), doctor, voided.ID, paper()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Void(t.Context(), doctor, voided.ID, "x"); err != nil {
		t.Fatal(err)
	}
	ids, err := e.svc.PrescriptionIDsForVisit(t.Context(), facA, visKen)
	if err != nil || !slices.Equal(ids, []string{signed.ID}) {
		t.Errorf("ids %v (draft %s): %v", ids, draft.ID, err)
	}
}

func TestAuditNeverHoldsMedicineText(t *testing.T) {
	e := newEnv(t)
	p := e.draft(t, doctor)
	if _, err := e.svc.Update(t.Context(), doctor, p.ID, draftIn()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Sign(t.Context(), doctor, p.ID, service.SignRequest{DestinationKind: "pharmacy", PharmacyID: pharmaID, SigningPin: "482916"}); err != nil {
		t.Fatal(err)
	}
	_, _ = e.svc.Get(t.Context(), doctor, p.ID)
	_, _ = e.svc.List(t.Context(), doctor, domain.ListFilter{PatientID: patKen}, "signed")
	_, _ = e.svc.Void(t.Context(), doctor, p.ID, "Wrong dose written")
	_, _ = e.svc.Medications(t.Context(), doctor, patKen)
	seen := map[string]bool{}
	for _, a := range e.au.Entries {
		seen[a.Action] = true
		blob := fmt.Sprint(a.Metadata, a.Resource, a.ResourceID)
		for _, secret := range []string{"Paracetamol", "Ambroxol", "Salsabila", "5 mL", "fever", "Wrong dose", "Apotek"} {
			if strings.Contains(blob, secret) {
				t.Errorf("audit %s leaks %q: %v", a.Action, secret, a.Metadata)
			}
		}
		if a.FacilityID != facA || a.ActorID != doctor.UserID || a.PatientID != patKen {
			t.Errorf("audit %s: %+v", a.Action, a)
		}
	}
	for _, action := range []string{"rx.create", "rx.update", "rx.sign", "rx.send", "rx.read", "rx.list", "rx.void", "medication.read"} {
		if !seen[action] {
			t.Errorf("no audit row for %s", action)
		}
	}
}

// brokenAudit fails every audit write.
type brokenAudit struct{}

func (brokenAudit) Record(context.Context, audit.Entry) error { return errors.New("audit store down") }

func TestNoAuditNoDraft(t *testing.T) {
	e := newEnv(t)
	broken := service.New(e.store, brokenAudit{}, e.visits, rxtestPatients(e))
	if _, err := broken.Create(t.Context(), doctor, draftIn()); err == nil {
		t.Fatal("a draft whose audit row cannot be written must not be created")
	}
	page, _ := e.svc.List(t.Context(), doctor, domain.ListFilter{}, "")
	if len(page.Rows) != 0 {
		t.Errorf("the draft must be discarded: %v", page.Rows)
	}
}
