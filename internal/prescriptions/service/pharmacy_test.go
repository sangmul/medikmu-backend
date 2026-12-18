package service_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

// The pharmacy facility's id is the pharmacy id the clinic sends to (pharmaID).
var (
	apt       = authctx.Principal{UserID: "20000000-0000-4000-8000-000000000001", FacilityID: pharmaID, Role: "pharmacist"}
	apt2      = authctx.Principal{UserID: "20000000-0000-4000-8000-000000000002", FacilityID: pharmaID, Role: "pharmacist"}
	pharmAdm  = authctx.Principal{UserID: "20000000-0000-4000-8000-000000000003", FacilityID: pharmaID, Role: "admin"}
	pharmStaf = authctx.Principal{UserID: "20000000-0000-4000-8000-000000000004", FacilityID: pharmaID, Role: "staff"}
	pharmDoc  = authctx.Principal{UserID: "20000000-0000-4000-8000-000000000005", FacilityID: pharmaID, Role: "doctor"}
	thirdPh   = authctx.Principal{UserID: "20000000-0000-4000-8000-0000000000b1", FacilityID: facB, Role: "pharmacist"} // a pharmacist of an unrelated facility
)

// sent signs a draft of doctor to the pharmacy and returns its id.
func (e *env) sent(t *testing.T) string {
	t.Helper()
	p := e.draft(t, doctor)
	if _, err := e.svc.Sign(t.Context(), doctor, p.ID, service.SignRequest{DestinationKind: "pharmacy", PharmacyID: pharmaID, SigningPin: "482916"}); err != nil {
		t.Fatalf("sign and send: %v", err)
	}
	return p.ID
}

func isInvalidTransition(err error) *domain.InvalidTransitionError {
	var it *domain.InvalidTransitionError
	if errors.As(err, &it) {
		return it
	}
	return nil
}

func (e *env) auditBy(facilityID, action string) []audit.Entry {
	var out []audit.Entry
	for _, a := range e.au.Entries {
		if a.FacilityID == facilityID && a.Action == action {
			out = append(out, a)
		}
	}
	return out
}

func TestPharmacyDirectory(t *testing.T) {
	e := newEnv(t)
	for _, who := range []authctx.Principal{doctor, admin} {
		list, err := e.svc.Pharmacies(t.Context(), who, domain.PharmacyQuery{})
		if err != nil || len(list) != 1 || list[0].ID != pharmaID {
			t.Errorf("%s: %v %v", who.Role, list, err)
		}
	}
	if list, _ := e.svc.Pharmacies(t.Context(), doctor, domain.PharmacyQuery{Q: "nothing like it"}); len(list) != 0 {
		t.Errorf("query: %v", list)
	}
	for _, who := range []authctx.Principal{nurse, pharm, apt} {
		if _, err := e.svc.Pharmacies(t.Context(), who, domain.PharmacyQuery{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", who.Role, err)
		}
	}
	if f := fields(t, mustErr(e.svc.Pharmacies(t.Context(), doctor, domain.PharmacyQuery{Limit: 101}))); f["limit"] == "" {
		t.Errorf("limit: %v", f)
	}
	if f := fields(t, mustErr(e.svc.Pharmacies(t.Context(), doctor, domain.PharmacyQuery{Q: strings.Repeat("a", 101)}))); f["q"] == "" {
		t.Errorf("q: %v", f)
	}
}

func mustErr[T any](_ T, err error) error { return err }

func TestPharmacyQueueShowsOnlyWhatIsAddressedToIt(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	// A paper copy, a draft and a prescription sent elsewhere never show up.
	paperRx := e.draft(t, doctor)
	if _, err := e.svc.Sign(t.Context(), doctor, paperRx.ID, paper()); err != nil {
		t.Fatal(err)
	}
	e.draft(t, doctor)

	page, err := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 1 || page.Rows[0].ID != id || page.Counts.SentToPharmacy != 1 || page.Counts.Preparing != 0 {
		t.Fatalf("queue: %+v", page)
	}
	row := page.Rows[0]
	if row.Patient.FullName != "Salsabila Nur" || row.Patient.BirthDate != "2024-07-14" || row.Patient.Sex != "F" || row.Patient.PaymentType != "bpjs" ||
		len(row.Patient.Allergies) != 1 || row.PrescriberName != "dr. Anindya Prameswari, Sp.A" || row.PrescriberFacility != "Klinik Sehat Bersama" ||
		len(row.Items) != 2 || row.SentAt.IsZero() || row.Number == "" {
		t.Errorf("row: %+v", row)
	}
	a := lastAudit(e)
	if a.Action != "rx.pharmacy_list" || a.FacilityID != pharmaID || a.ActorID != apt.UserID || a.PatientID != "" {
		t.Errorf("list audit: %+v", a)
	}

	// The prescription of the clinic that is not addressed to the pharmacy is a 404 for it.
	if _, err := e.svc.PharmacyGet(t.Context(), apt, paperRx.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("paper copy: %v", err)
	}
	// A third facility sees nothing and reads nothing.
	if page, err := e.svc.PharmacyList(t.Context(), thirdPh, service.PharmacyQueue{}); err != nil || len(page.Rows) != 0 || page.Counts.SentToPharmacy != 0 {
		t.Errorf("third facility queue: %+v %v", page, err)
	}
	for name, call := range map[string]func() error{
		"get":    func() error { return mustErr(e.svc.PharmacyGet(t.Context(), thirdPh, id)) },
		"verify": func() error { return mustErr(e.svc.Verify(t.Context(), thirdPh, id, service.ActionRequest{})) },
		"return": func() error {
			return mustErr(e.svc.Return(t.Context(), thirdPh, id, service.ActionRequest{Reason: "wrong dose"}))
		},
	} {
		if err := call(); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("third facility %s: %v", name, err)
		}
	}
	// A pharmacy cannot reach the clinic's own endpoints.
	if _, err := e.svc.Get(t.Context(), apt, id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist reads /prescriptions: %v", err)
	}
	if _, err := e.svc.PharmacyGet(t.Context(), apt, "not-an-id"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}
}

func TestPharmacyQueueFiltersAndValidation(t *testing.T) {
	e := newEnv(t)
	e.sent(t)
	for _, c := range []struct {
		req   service.PharmacyQueue
		field string
	}{
		{service.PharmacyQueue{Statuses: "draft"}, "status"},
		{service.PharmacyQueue{Statuses: "preparing,signed"}, "status"},
		{service.PharmacyQueue{From: "2026-13-01"}, "from"},
		{service.PharmacyQueue{From: "2026-12-05", To: "2026-12-01"}, "to"},
		{service.PharmacyQueue{Limit: 101}, "limit"},
		{service.PharmacyQueue{Limit: -1}, "limit"},
		{service.PharmacyQueue{Q: strings.Repeat("x", 101)}, "q"},
	} {
		if f := fields(t, mustErr(e.svc.PharmacyList(t.Context(), apt, c.req))); f[c.field] == "" {
			t.Errorf("%+v: %v", c.req, f)
		}
	}
	for _, q := range []string{"salsabila", "RX-26"} {
		page, err := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{Q: q})
		if err != nil || len(page.Rows) != 1 {
			t.Errorf("q=%q: %+v %v", q, page, err)
		}
	}
	if page, _ := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{Statuses: "preparing"}); len(page.Rows) != 0 {
		t.Errorf("status filter: %+v", page)
	}
	// The audit row of a search holds the filters' count, never the text.
	_, _ = e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{Q: "salsabila"})
	if m := fmt.Sprint(lastAudit(e).Metadata); strings.Contains(strings.ToLower(m), "salsabila") {
		t.Errorf("audit leaks the search: %s", m)
	}
}

func TestPharmacyPaging(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 3; i++ {
		e.sent(t)
		*e.clock = e.clock.Add(1e9 * 60)
	}
	var seen []string
	var cur *domain.Cursor
	for {
		page, err := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{Limit: 2, Cursor: cur})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Rows {
			seen = append(seen, r.ID)
		}
		if page.Next == nil {
			break
		}
		cur = page.Next
	}
	if len(seen) != 3 || seen[0] == seen[1] || seen[1] == seen[2] {
		t.Errorf("paging: %v", seen)
	}
}

func TestPharmacyHappyPath(t *testing.T) {
	e := newEnv(t)
	e.store.People[apt.UserID], e.store.People[apt2.UserID] = "apt. Wulan", "apt. Rina"
	id := e.sent(t)

	v, err := e.svc.Verify(t.Context(), apt, id, service.ActionRequest{Note: "Syrup out of stock, substitute brand available"})
	if err != nil || v.Status != "preparing" || v.VerifiedByName != "apt. Wulan" || v.VerifiedAt == nil || v.PharmacyNote == "" {
		t.Fatalf("verify: %+v %v", v, err)
	}
	// Audit rows land in both facilities: the pharmacy's own log and the prescribing clinic's.
	if rows := e.auditBy(pharmaID, "rx.verify"); len(rows) != 1 || rows[0].ActorID != apt.UserID || rows[0].ResourceID != id {
		t.Errorf("pharmacy audit: %+v", rows)
	}
	if rows := e.auditBy(facA, "rx.pharmacy_event"); len(rows) != 1 || rows[0].ActorID != apt.UserID || rows[0].PatientID != patKen || rows[0].ActorRole != "pharmacist" {
		t.Errorf("prescriber audit: %+v", rows)
	}

	r, err := e.svc.Ready(t.Context(), apt, id, service.ActionRequest{Note: "Ready at counter 2"})
	if err != nil || r.Status != "ready_for_pickup" || r.ReadyAt == nil || r.PharmacyNote != "Ready at counter 2" {
		t.Fatalf("ready: %+v %v", r, err)
	}
	if len(e.notifier.ReadyNotices) != 1 || e.notifier.ReadyNotices[0].PrescriptionID != id || e.notifier.ReadyNotices[0].PatientID != patKen {
		t.Errorf("ready notice: %+v", e.notifier.ReadyNotices)
	}

	c, err := e.svc.Collect(t.Context(), apt2, id, service.ActionRequest{CollectedBy: "other", CollectorName: "Pak Budi (uncle)", IDChecked: true})
	if err != nil || c.Status != "collected" || c.CollectedAt == nil || c.CollectedByName != "Pak Budi (uncle)" {
		t.Fatalf("collect: %+v %v", c, err)
	}
	if len(e.dispense.Calls) != 1 || e.dispense.Calls[0] != id {
		t.Errorf("dispense hook: %v", e.dispense.Calls)
	}
	for _, action := range []string{"rx.verify", "rx.ready", "rx.collect"} {
		if len(e.auditBy(pharmaID, action)) != 1 {
			t.Errorf("missing %s in the pharmacy log", action)
		}
	}
	if n := len(e.auditBy(facA, "rx.pharmacy_event")); n != 3 {
		t.Errorf("prescriber log has %d pharmacy events", n)
	}
	// Nobody's name, reason or note is in any audit row.
	for _, a := range e.au.Entries {
		if m := fmt.Sprint(a.Metadata); strings.Contains(m, "Budi") || strings.Contains(m, "counter") || strings.Contains(m, "substitute") {
			t.Errorf("audit leaks: %s %s", a.Action, m)
		}
	}

	// The prescriber's view shows the hand-off, and a collected prescription can no longer be voided.
	p, err := e.svc.Get(t.Context(), doctor, id)
	if err != nil || p.Status != "collected" || p.VerifiedByName != "apt. Wulan" || p.ReadyAt == nil || p.CollectedByName != "Pak Budi (uncle)" || p.PharmacyNote != "Ready at counter 2" {
		t.Errorf("prescriber view: %+v %v", p, err)
	}
	var steps []string
	for _, h := range p.History {
		steps = append(steps, h.Status)
	}
	if got := strings.Join(steps, ","); got != "sent_to_pharmacy,preparing,ready_for_pickup,collected" {
		t.Errorf("history: %s", got)
	}
	if _, err := e.svc.Void(t.Context(), doctor, id, "mistake"); !errors.Is(err, domain.ErrCollected) {
		t.Errorf("void collected: %v", err)
	}
	if got := e.dispense.Calls; len(got) != 1 {
		t.Errorf("dispensed %d times", len(got))
	}
}

func TestPharmacyCollectedByThePatient(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	for _, f := range []func() error{
		func() error { return mustErr(e.svc.Verify(t.Context(), apt, id, service.ActionRequest{})) },
		func() error { return mustErr(e.svc.Ready(t.Context(), apt, id, service.ActionRequest{})) },
	} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	c, err := e.svc.Collect(t.Context(), apt, id, service.ActionRequest{CollectedBy: "patient_or_guardian", IDChecked: true})
	if err != nil || c.CollectedByName != "Salsabila Nur" {
		t.Errorf("patient collects: %+v %v", c, err)
	}
	page, _ := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{})
	if page.Counts.CollectedToday != 1 || len(page.Rows) != 0 {
		t.Errorf("counts: %+v", page)
	}
}

func TestPharmacyInvalidTransitions(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	act := map[string]func() error{
		"ready": func() error { return mustErr(e.svc.Ready(t.Context(), apt, id, service.ActionRequest{})) },
		"collect": func() error {
			return mustErr(e.svc.Collect(t.Context(), apt, id, service.ActionRequest{CollectedBy: "patient_or_guardian", IDChecked: true}))
		},
		"verify": func() error { return mustErr(e.svc.Verify(t.Context(), apt, id, service.ActionRequest{})) },
		"return": func() error {
			return mustErr(e.svc.Return(t.Context(), apt, id, service.ActionRequest{Reason: "dose too high"}))
		},
	}
	// From sent_to_pharmacy only verify and return are allowed.
	for _, name := range []string{"ready", "collect"} {
		if it := isInvalidTransition(act[name]()); it == nil || it.From != "sent_to_pharmacy" {
			t.Errorf("%s from sent: %v", name, it)
		}
	}
	if err := act["verify"](); err != nil {
		t.Fatal(err)
	}
	if it := isInvalidTransition(act["verify"]()); it == nil || it.From != "preparing" {
		t.Errorf("verify twice: %v", it)
	}
	if it := isInvalidTransition(act["collect"]()); it == nil {
		t.Errorf("collect before ready: %v", it)
	}
	if err := act["ready"](); err != nil {
		t.Fatal(err)
	}
	if it := isInvalidTransition(act["return"]()); it == nil || it.From != "ready_for_pickup" {
		t.Errorf("return after ready: %v", it)
	}
	if err := act["collect"](); err != nil {
		t.Fatal(err)
	}
	for name, f := range act {
		if it := isInvalidTransition(f()); it == nil || it.From != "collected" {
			t.Errorf("%s after collected: %v", name, it)
		}
	}
}

func TestPharmacyVoidedByTheDoctorCannotBePrepared(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	if _, err := e.svc.Void(t.Context(), doctor, id, "wrong patient"); err != nil {
		t.Fatal(err)
	}
	if it := isInvalidTransition(mustErr(e.svc.Verify(t.Context(), apt, id, service.ActionRequest{}))); it == nil || it.From != "void" {
		t.Errorf("verify void: %v", it)
	}
	if page, _ := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{}); len(page.Rows) != 0 {
		t.Errorf("a void prescription leaves the default queue: %+v", page.Rows)
	}
	// The doctor cannot void it once the pharmacy has started.
	id2 := e.sent(t)
	if _, err := e.svc.Verify(t.Context(), apt, id2, service.ActionRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Void(t.Context(), doctor, id2, "changed my mind"); !errors.Is(err, domain.ErrInPreparation) {
		t.Errorf("void in preparation: %v", err)
	}
}

func TestPharmacyReturnAndResend(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	if f := fields(t, mustErr(e.svc.Return(t.Context(), apt, id, service.ActionRequest{Reason: "no"}))); f["reason"] != "Tell the doctor why, in a few words." {
		t.Errorf("short reason: %v", f)
	}
	if f := fields(t, mustErr(e.svc.Return(t.Context(), apt, id, service.ActionRequest{Reason: strings.Repeat("x", 301)}))); f["reason"] == "" {
		t.Errorf("long reason: %v", f)
	}
	r, err := e.svc.Return(t.Context(), apt, id, service.ActionRequest{Reason: "Dose of ambroxol too high for 11.8 kg", Note: "Please call the pharmacy"})
	if err != nil || r.Status != "returned_to_doctor" || r.ReturnReason == "" {
		t.Fatalf("return: %+v %v", r, err)
	}
	if len(e.notifier.ReturnedNotices) != 1 || e.notifier.ReturnedNotices[0].PrescriberID != doctor.UserID ||
		e.notifier.ReturnedNotices[0].PrescriberFacilityID != facA || e.notifier.ReturnedNotices[0].PrescriptionID != id {
		t.Errorf("return notice: %+v", e.notifier.ReturnedNotices)
	}
	if m := fmt.Sprint(e.auditBy(pharmaID, "rx.return")[0].Metadata); strings.Contains(m, "ambroxol") || strings.Contains(m, "call the pharmacy") {
		t.Errorf("audit leaks the reason: %s", m)
	}
	p, _ := e.svc.Get(t.Context(), doctor, id)
	if p.Status != "returned_to_doctor" || p.ReturnReason != "Dose of ambroxol too high for 11.8 kg" || p.PharmacyNote != "Please call the pharmacy" {
		t.Errorf("the doctor sees the reason: %+v", p)
	}
	number := p.Number

	// Not the author, not a doctor of another facility, not before it is returned.
	req := service.ResendRequest{DestinationKind: "pharmacy", PharmacyID: pharmaID}
	if _, err := e.svc.Resend(t.Context(), doctor2, id, req); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("other doctor: %v", err)
	}
	if _, err := e.svc.Resend(t.Context(), doctorB, id, req); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
	if _, err := e.svc.Resend(t.Context(), nurse, id, req); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("nurse: %v", err)
	}
	if f := fields(t, mustErr(e.svc.Resend(t.Context(), doctor, id, service.ResendRequest{DestinationKind: "paper"}))); f["destination.kind"] == "" {
		t.Errorf("paper: %v", f)
	}
	if f := fields(t, mustErr(e.svc.Resend(t.Context(), doctor, id, service.ResendRequest{DestinationKind: "pharmacy", PharmacyID: "x"}))); f["destination.pharmacy_id"] == "" {
		t.Errorf("id: %v", f)
	}
	if _, err := e.svc.Resend(t.Context(), doctor, id, service.ResendRequest{DestinationKind: "pharmacy", PharmacyID: "f0000000-0000-4000-8000-0000000000ff"}); !errors.Is(err, domain.ErrPharmacyNotFound) {
		t.Errorf("unknown pharmacy: %v", err)
	}

	// The doctor corrects the lines of the returned prescription; the safety check runs again and may block the resend.
	fix := draftIn()
	fix.Items = fix.Items[:1]
	if u, err := e.svc.Update(t.Context(), doctor, id, fix); err != nil || len(u.Items) != 1 || u.Status != "returned_to_doctor" {
		t.Fatalf("update returned: %+v %v", u, err)
	}
	e.safety.Issues = []domain.SafetyIssue{{ItemIndex: 0, Level: domain.LevelStop, Code: "dose_exceeds_maximum", Message: "too high"}}
	var sf *domain.SafetyFailedError
	if _, err := e.svc.Resend(t.Context(), doctor, id, req); !errors.As(err, &sf) {
		t.Fatalf("safety: %v", err)
	}
	e.safety.Issues = nil
	got, err := e.svc.Resend(t.Context(), doctor, id, req)
	if err != nil || got.Status != "sent_to_pharmacy" || got.Number != number || got.ReturnReason != "" || got.VerifiedByName != "" {
		t.Fatalf("resend: %+v %v", got, err)
	}
	var steps []string
	for _, h := range got.History {
		steps = append(steps, h.Status)
	}
	if s := strings.Join(steps, ","); s != "sent_to_pharmacy,returned_to_doctor,sent_to_pharmacy" {
		t.Errorf("history keeps every step: %s", s)
	}
	if a := e.auditBy(facA, "rx.resend"); len(a) != 1 || a[0].ActorID != doctor.UserID || a[0].PatientID != patKen {
		t.Errorf("resend audit: %+v", a)
	}
	if page, _ := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{}); len(page.Rows) != 1 || len(page.Rows[0].Items) != 1 {
		t.Errorf("the pharmacy sees the corrected prescription again: %+v", page.Rows)
	}
	if _, err := e.svc.Resend(t.Context(), doctor, id, req); isInvalidTransition(err) == nil {
		t.Errorf("resend twice: %v", err)
	}
	// A returned prescription can also be voided by its doctor.
	id2 := e.sent(t)
	_, _ = e.svc.Return(t.Context(), apt, id2, service.ActionRequest{Reason: "not in stock"})
	if v, err := e.svc.Void(t.Context(), doctor, id2, "no longer needed"); err != nil || v.Status != "void" {
		t.Errorf("void returned: %+v %v", v, err)
	}
}

func TestResendRefusesAnEditedPrescription(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	_, _ = e.svc.Return(t.Context(), apt, id, service.ActionRequest{Reason: "dose is wrong"})
	// The store refuses a resend whose prescription changed after the safety check read it.
	p, _ := e.store.Get(t.Context(), facA, id)
	err := e.store.Resend(t.Context(), facA, id, domain.ResendInput{ActorID: doctor.UserID, Destination: domain.Destination{Kind: "pharmacy", PharmacyID: pharmaID, PharmacyName: "x"},
		At: p.UpdatedAt.Add(1e9), ExpectedUpdatedAt: p.UpdatedAt.Add(-1e9)})
	if !errors.Is(err, domain.ErrChanged) {
		t.Errorf("stale resend: %v", err)
	}
}

func TestPharmacistRequired(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	e.settings.Required[pharmaID] = true
	for _, who := range []authctx.Principal{pharmAdm, pharmStaf} {
		for name, f := range map[string]func() error{
			"verify": func() error { return mustErr(e.svc.Verify(t.Context(), who, id, service.ActionRequest{})) },
			"return": func() error {
				return mustErr(e.svc.Return(t.Context(), who, id, service.ActionRequest{Reason: "wrong dose"}))
			},
			"ready": func() error { return mustErr(e.svc.Ready(t.Context(), who, id, service.ActionRequest{})) },
			"collect": func() error {
				return mustErr(e.svc.Collect(t.Context(), who, id, service.ActionRequest{CollectedBy: "patient_or_guardian", IDChecked: true}))
			},
		} {
			if err := f(); !errors.Is(err, domain.ErrPharmacistRequired) {
				t.Errorf("%s %s: %v", who.Role, name, err)
			}
		}
		// Reading stays open.
		if page, err := e.svc.PharmacyList(t.Context(), who, service.PharmacyQueue{}); err != nil || len(page.Rows) != 1 {
			t.Errorf("%s reads: %v", who.Role, err)
		}
		if _, err := e.svc.PharmacyGet(t.Context(), who, id); err != nil {
			t.Errorf("%s reads one: %v", who.Role, err)
		}
	}
	if p, _ := e.store.Get(t.Context(), facA, id); p.Status != "sent_to_pharmacy" {
		t.Errorf("nothing changed: %s", p.Status)
	}
	if _, err := e.svc.Verify(t.Context(), apt, id, service.ActionRequest{}); err != nil {
		t.Errorf("pharmacist: %v", err)
	}
	// Without the switch admin and staff may act.
	e.settings.Required[pharmaID] = false
	if _, err := e.svc.Ready(t.Context(), pharmStaf, id, service.ActionRequest{}); err != nil {
		t.Errorf("staff acts when no pharmacist is required: %v", err)
	}
	// Roles of the pharmacy that may not even read.
	for _, who := range []authctx.Principal{pharmDoc, {UserID: apt.UserID, FacilityID: pharmaID, Role: "nurse"}, {UserID: apt.UserID, FacilityID: pharmaID, Role: "finance"}, {UserID: apt.UserID}} {
		if _, err := e.svc.PharmacyList(t.Context(), who, service.PharmacyQueue{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%q list: %v", who.Role, err)
		}
		if _, err := e.svc.Verify(t.Context(), who, id, service.ActionRequest{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%q verify: %v", who.Role, err)
		}
	}
}

func TestCollectValidationAndDispenserFailure(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	_, _ = e.svc.Verify(t.Context(), apt, id, service.ActionRequest{})
	_, _ = e.svc.Ready(t.Context(), apt, id, service.ActionRequest{})

	for _, c := range []struct {
		req   service.ActionRequest
		field string
	}{
		{service.ActionRequest{CollectedBy: "someone", IDChecked: true}, "collected_by"},
		{service.ActionRequest{CollectedBy: "other", IDChecked: true}, "collector_name"},
		{service.ActionRequest{CollectedBy: "other", CollectorName: "Bo", IDChecked: true}, "collector_name"},
		{service.ActionRequest{CollectedBy: "other", CollectorName: strings.Repeat("n", 121), IDChecked: true}, "collector_name"},
	} {
		if f := fields(t, mustErr(e.svc.Collect(t.Context(), apt, id, c.req))); f[c.field] == "" {
			t.Errorf("%+v: %v", c.req, f)
		}
	}
	if f := fields(t, mustErr(e.svc.Collect(t.Context(), apt, id, service.ActionRequest{CollectedBy: "other", IDChecked: true}))); f["collector_name"] != "Write who is collecting." {
		t.Errorf("message: %v", f)
	}
	if err := mustErr(e.svc.Collect(t.Context(), apt, id, service.ActionRequest{CollectedBy: "patient_or_guardian"})); !errors.Is(err, domain.ErrIDNotChecked) {
		t.Errorf("id not checked: %v", err)
	}
	if len(e.dispense.Calls) != 0 {
		t.Fatalf("the hook ran for a refused request: %v", e.dispense.Calls)
	}

	// A failing dispenser leaves the status where it was, writes no audit row and sends no notice.
	e.dispense.Err = errors.New("stock service down")
	before := len(e.au.Entries)
	if _, err := e.svc.Collect(t.Context(), apt, id, service.ActionRequest{CollectedBy: "patient_or_guardian", IDChecked: true}); err == nil || !strings.Contains(err.Error(), "dispense") {
		t.Fatalf("dispenser failure: %v", err)
	}
	if p, _ := e.store.Get(t.Context(), facA, id); p.Status != "ready_for_pickup" || p.CollectedAt != nil {
		t.Errorf("status moved despite the failed hook: %+v", p)
	}
	if len(e.au.Entries) != before {
		t.Errorf("audit rows written for a failed collect")
	}
	e.dispense.Err = nil
	if _, err := e.svc.Collect(t.Context(), apt, id, service.ActionRequest{CollectedBy: "patient_or_guardian", IDChecked: true}); err != nil {
		t.Errorf("retry after the hook recovers: %v", err)
	}
}

func TestNotificationFailureDoesNotFailTheAction(t *testing.T) {
	e := newEnv(t)
	e.notifier.Err = errors.New("push down")
	id := e.sent(t)
	if _, err := e.svc.Return(t.Context(), apt, id, service.ActionRequest{Reason: "wrong strength"}); err != nil {
		t.Errorf("return with a failing notifier: %v", err)
	}
}

func TestConcurrentVerifyHasOneWinner(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		who := apt
		if i%2 == 1 {
			who = apt2
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.svc.Verify(t.Context(), who, id, service.ActionRequest{})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			wins++
		case isInvalidTransition(err) != nil:
			conflicts++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if wins != 1 || conflicts != 7 {
		t.Errorf("wins=%d conflicts=%d", wins, conflicts)
	}
	if n := len(e.auditBy(pharmaID, "rx.verify")); n != 1 {
		t.Errorf("%d verify audit rows", n)
	}
}

func TestPharmacyAuditFailsClosed(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	e.au.Err = errors.New("audit down")
	if _, err := e.svc.PharmacyGet(t.Context(), apt, id); err == nil {
		t.Error("a read without an audit row must fail")
	}
	if _, err := e.svc.PharmacyList(t.Context(), apt, service.PharmacyQueue{}); err == nil {
		t.Error("a list without an audit row must fail")
	}
}
