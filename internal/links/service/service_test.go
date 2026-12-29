package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/links/domain"
	"github.com/sangmul/medikmu-backend/internal/links/linkstest"
	"github.com/sangmul/medikmu-backend/internal/links/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	facA     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	userA    = "f0000000-0000-4000-8000-0000000000f1"
	userB    = "f0000000-0000-4000-8000-0000000000f2"
	memA     = "aa000000-0000-4000-8000-000000000001"
	memA2    = "aa000000-0000-4000-8000-000000000002"
	memB     = "aa000000-0000-4000-8000-000000000003"
	patKen   = "c0000000-0000-4000-8000-00000000000c"
	patOther = "c0000000-0000-4000-8000-0000000000dd"
	staffID  = "e0000000-0000-4000-8000-000000000002"
	apptID   = "a1000000-0000-4000-8000-000000000001"
)

var clock = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

type env struct {
	svc   *service.Service
	mem   *linkstest.Memory
	audit *audit.Memory
	now   time.Time
	appt  *fakeAppts
	pats  *fakePatients
}

type fakeAppts struct {
	facts map[string]domain.VisitFacts
	set   map[string]string
	fail  error
}

func (f *fakeAppts) Facts(_ context.Context, facility, id string) (domain.VisitFacts, error) {
	if facility != facA {
		return domain.VisitFacts{}, domain.ErrAppointmentNotFound
	}
	v, ok := f.facts[id]
	if !ok {
		return domain.VisitFacts{}, domain.ErrAppointmentNotFound
	}
	return v, nil
}

func (f *fakeAppts) SetPatient(_ context.Context, _, id, patient string) error {
	if f.fail != nil {
		return f.fail
	}
	f.set[id] = patient
	return nil
}

type fakePatients struct {
	mem     *linkstest.Memory
	exists  map[string]bool
	created []domain.PatientInput
}

func (f *fakePatients) Exists(_ context.Context, facility, id string) (bool, error) {
	return facility == facA && f.exists[id], nil
}

func (f *fakePatients) Create(_ context.Context, _ domain.PrincipalRef, in domain.PatientInput, consent bool) (string, error) {
	if !consent {
		return "", &domain.ValidationError{Fields: map[string]string{"create.consent": "required"}}
	}
	f.created = append(f.created, in)
	id := fmt.Sprintf("c0000000-0000-4000-8000-%012d", 100+len(f.created))
	f.exists[id] = true
	f.mem.AddPatient(domain.Candidate{PatientID: id, FacilityID: facA, MRN: "RM-9", Phone: in.Phone})
	return id, nil
}

func newEnv(t *testing.T) *env {
	t.Helper()
	mem := linkstest.NewMemory()
	mem.AddMember(userA, memA)
	mem.AddMember(userA, memA2)
	mem.AddMember(userB, memB)
	mem.AddPatient(domain.Candidate{PatientID: patKen, FacilityID: facA, MRN: "RM-000231", Phone: "+62 812-3456-5566", NIK: "3171234567891234"})
	mem.AddPatient(domain.Candidate{PatientID: patOther, FacilityID: facB, MRN: "RM-000001", Phone: "081200000000"})
	e := &env{mem: mem, audit: &audit.Memory{}, now: clock,
		appt: &fakeAppts{facts: map[string]domain.VisitFacts{apptID: {ID: apptID, FamilyMemberID: memA, BookedByUserID: userA}}, set: map[string]string{}},
		pats: &fakePatients{mem: mem, exists: map[string]bool{patKen: true}}}
	e.svc = service.New(mem, e.audit, service.WithClock(func() time.Time { return e.now }), service.WithPatients(e.pats), service.WithAppointments(e.appt))
	return e
}

func app(id string) authctx.Principal { return authctx.Principal{UserID: id} }
func desk(role string) authctx.Principal {
	return authctx.Principal{UserID: staffID, FacilityID: facA, Role: role}
}

func claim(method, value string) service.ClaimInput {
	return service.ClaimInput{FacilityID: facA, MRN: "RM-000231", BirthDate: "2024-08-14", Method: method, Value: value}
}

func TestClaimHappyPath(t *testing.T) {
	e := newEnv(t)
	v, err := e.svc.Claim(t.Context(), app(userA), memA, claim(domain.MethodPhoneLast4, "5566"))
	if err != nil || v.Status != "active" || v.CreatedVia != "claim" || v.PatientID != patKen || v.FamilyMemberID != memA {
		t.Fatalf("claim: %+v %v", v, err)
	}
	// MRN case does not matter; the NIK method works too (on the other member of the account, at another record).
	in := claim(domain.MethodNIKLast4, "1234")
	in.MRN = "rm-000231"
	if _, err := e.svc.Claim(t.Context(), app(userA), memA2, in); !errors.Is(err, domain.ErrPatientAlreadyLinked) {
		t.Fatalf("same record, other member: %v", err)
	}
	rows := e.audit.Entries
	if len(rows) != 1 || rows[0].Action != "patient_link.create" || rows[0].ActorID != userA || rows[0].FacilityID != facA {
		t.Fatalf("audit: %+v", rows)
	}
	if raw := fmt.Sprint(rows[0].Metadata); strings.Contains(raw, "5566") || strings.Contains(raw, "RM-000231") {
		t.Errorf("audit holds submitted values: %s", raw)
	}
	links, err := e.svc.List(t.Context(), app(userA), memA)
	if err != nil || len(links) != 1 || links[0].MRN != "RM-000231" {
		t.Errorf("list: %+v %v", links, err)
	}
}

func TestClaimMismatchesAreIdentical(t *testing.T) {
	e := newEnv(t)
	cases := map[string]service.ClaimInput{
		"wrong mrn":      func() service.ClaimInput { c := claim("phone_last4", "5566"); c.MRN = "RM-999999"; return c }(),
		"wrong facility": func() service.ClaimInput { c := claim("phone_last4", "5566"); c.FacilityID = facB; return c }(),
		"unknown facility": func() service.ClaimInput {
			c := claim("phone_last4", "5566")
			c.FacilityID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
			return c
		}(),
		"wrong phone": claim("phone_last4", "0000"),
		"wrong nik":   claim("nik_last4", "0000"),
		"bad code":    claim("clinic_code", "ABCD-2345"),
	}
	var first error
	for name, in := range cases {
		_, err := e.svc.Claim(t.Context(), app(userA), memA, in)
		if !errors.Is(err, domain.ErrLinkNotFound) {
			t.Errorf("%s: %v", name, err)
		}
		if first == nil {
			first = err
		} else if err.Error() != first.Error() {
			t.Errorf("%s answers differently: %v vs %v", name, err, first)
		}
		// Never a hint which part failed: the error carries no detail.
		if strings.Contains(err.Error(), "mrn") || strings.Contains(err.Error(), "phone") {
			t.Errorf("hint: %v", err)
		}
		e.now = e.now.Add(2 * time.Hour) // stay under the hourly limit
	}
}

func TestClaimValidationNeedsNoAttempt(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 10; i++ { // validation errors do not count towards the limits
		var ve *domain.ValidationError
		if _, err := e.svc.Claim(t.Context(), app(userA), memA, service.ClaimInput{Method: "magic"}); !errors.As(err, &ve) {
			t.Fatalf("validation: %v", err)
		}
	}
	var ve *domain.ValidationError
	_, err := e.svc.Claim(t.Context(), app(userA), memA, service.ClaimInput{FacilityID: "x", MRN: "", BirthDate: "14-08-2024", Method: "phone_last4", Value: "12"})
	if !errors.As(err, &ve) {
		t.Fatal(err)
	}
	for _, k := range []string{"facility_id", "mrn", "birth_date", "verification.value"} {
		if ve.Fields[k] == "" {
			t.Errorf("missing %s: %v", k, ve.Fields)
		}
	}
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566")); err != nil {
		t.Errorf("claim after validation failures: %v", err)
	}
}

func TestClaimOwnershipAndRoles(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Claim(t.Context(), app(userB), memA, claim("phone_last4", "5566")); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("another account's member: %v", err)
	}
	if _, err := e.svc.Claim(t.Context(), desk("admin"), memA, claim("phone_last4", "5566")); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff context: %v", err)
	}
	if _, err := e.svc.Claim(t.Context(), authctx.Principal{}, memA, claim("phone_last4", "5566")); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("anonymous: %v", err)
	}
	if _, err := e.svc.Claim(t.Context(), app(userA), "nope", claim("phone_last4", "5566")); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("malformed id: %v", err)
	}
}

func TestRecordClaimedByAOneIsNotClaimableByB(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Claim(t.Context(), app(userB), memB, claim("phone_last4", "5566")); !errors.Is(err, domain.ErrPatientAlreadyLinked) {
		t.Errorf("claimed by another account: %v", err)
	}
	// After the clinic unlinks it, B can.
	if err := e.svc.UnlinkPatient(t.Context(), desk("staff"), patKen); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Claim(t.Context(), app(userB), memB, claim("phone_last4", "5566")); err != nil {
		t.Errorf("after the clinic unlinked: %v", err)
	}
	// One record per member per facility.
	e.mem.AddPatient(domain.Candidate{PatientID: "c0000000-0000-4000-8000-0000000000ee", FacilityID: facA, MRN: "RM-000232", Phone: "0811111111"})
	second := claim("phone_last4", "1111")
	second.MRN = "RM-000232"
	if _, err := e.svc.Claim(t.Context(), app(userB), memB, second); !errors.Is(err, domain.ErrLinkExists) {
		t.Errorf("second record at the same facility: %v", err)
	}
}

func TestClaimRateLimitAndLockout(t *testing.T) {
	e := newEnv(t)
	wrong := claim("phone_last4", "0000")
	for i := 0; i < domain.MaxAttemptsPerHour; i++ {
		if _, err := e.svc.Claim(t.Context(), app(userA), memA, wrong); !errors.Is(err, domain.ErrLinkNotFound) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	var rl *domain.RateLimitedError
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566")); !errors.As(err, &rl) || rl.RetryAfter <= 0 {
		t.Fatalf("sixth attempt in the hour, even a correct one: %v", err)
	}
	// Another account is unaffected.
	if _, err := e.svc.Claim(t.Context(), app(userB), memB, wrong); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("other account: %v", err)
	}
	// Ten failures in 24 h lock the account for 24 hours, whatever the hourly count.
	for i := 0; i < 5; i++ {
		e.now = e.now.Add(61 * time.Minute)
		for j := 0; j < 2 && i*2+j+domain.MaxAttemptsPerHour < domain.LockoutFailures; j++ {
			if _, err := e.svc.Claim(t.Context(), app(userA), memA, wrong); err != nil && !errors.Is(err, domain.ErrLinkNotFound) {
				t.Fatalf("filling up failures: %v", err)
			}
		}
	}
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566")); !errors.As(err, &rl) {
		t.Fatalf("locked out: %v", err)
	}
	e.now = e.now.Add(25 * time.Hour)
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566")); err != nil {
		t.Errorf("after the lockout: %v", err)
	}
}

func TestClinicCode(t *testing.T) {
	e := newEnv(t)
	code, err := e.svc.CreateCode(t.Context(), desk("nurse"), patKen)
	if err != nil || len(code.Code) != 9 || code.Code[4] != '-' || !code.ExpiresAt.Equal(clock.Add(7*24*time.Hour)) {
		t.Fatalf("code: %+v %v", code, err)
	}
	for _, c := range code.Code {
		if strings.ContainsRune("ILO01", c) {
			t.Errorf("ambiguous character in %s", code.Code)
		}
	}
	for _, row := range e.audit.Entries {
		if strings.Contains(fmt.Sprint(row.Metadata), code.Code) {
			t.Error("the code is in the audit log")
		}
	}
	// A wrong code does not consume the right one; the right one works once, with or without the dash and in lower case.
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("clinic_code", "AAAA-AAAA")); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("wrong code: %v", err)
	}
	v, err := e.svc.Claim(t.Context(), app(userA), memA, claim("clinic_code", strings.ToLower(strings.ReplaceAll(code.Code, "-", ""))))
	if err != nil || v.PatientID != patKen {
		t.Fatalf("claim with code: %+v %v", v, err)
	}
	if err := e.svc.Unlink(t.Context(), app(userA), memA, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("clinic_code", code.Code)); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("a code works once: %v", err)
	}
	// A new code retires the older one; an expired one does not work.
	c1, _ := e.svc.CreateCode(t.Context(), desk("admin"), patKen)
	c2, _ := e.svc.CreateCode(t.Context(), desk("admin"), patKen)
	e.now = e.now.Add(time.Hour)
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("clinic_code", c1.Code)); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("superseded code: %v", err)
	}
	e.now = e.now.Add(8 * 24 * time.Hour)
	if _, err := e.svc.Claim(t.Context(), app(userA), memA, claim("clinic_code", c2.Code)); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("expired code: %v", err)
	}
	// Roles and scope.
	if _, err := e.svc.CreateCode(t.Context(), app(userA), patKen); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("patient context: %v", err)
	}
	if _, err := e.svc.CreateCode(t.Context(), desk("pharmacist"), patKen); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("role: %v", err)
	}
	if _, err := e.svc.CreateCode(t.Context(), desk("admin"), patOther); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("other facility's record: %v", err)
	}
}

func TestUnlinkOwnerAndClinic(t *testing.T) {
	e := newEnv(t)
	v, _ := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566"))
	if err := e.svc.Unlink(t.Context(), app(userB), memA, v.ID); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("stranger: %v", err)
	}
	if err := e.svc.Unlink(t.Context(), app(userA), memA2, v.ID); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("wrong member: %v", err)
	}
	if err := e.svc.Unlink(t.Context(), app(userA), memA, "nope"); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("malformed: %v", err)
	}
	if err := e.svc.Unlink(t.Context(), app(userA), memA, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Unlink(t.Context(), app(userA), memA, v.ID); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("twice: %v", err)
	}
	if err := e.svc.UnlinkPatient(t.Context(), desk("admin"), patKen); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("nothing to unlink: %v", err)
	}
	if err := e.svc.UnlinkPatient(t.Context(), app(userA), patKen); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("patient context: %v", err)
	}
	if linked, _ := e.svc.Linked(t.Context(), facA, patKen); linked {
		t.Error("still linked")
	}
	var actions []string
	for _, r := range e.audit.Entries {
		actions = append(actions, r.Action)
	}
	if strings.Join(actions, ",") != "patient_link.create,patient_link.revoke" {
		t.Errorf("audit: %v", actions)
	}
}

func TestAccessRuleContract(t *testing.T) {
	e := newEnv(t)
	v, err := e.svc.Claim(t.Context(), app(userA), memA, claim("phone_last4", "5566"))
	if err != nil {
		t.Fatal(err)
	}
	linkstest.CheckAccessRule(t, linkstest.Fixture{Resolver: e.svc, Owner: userA, Stranger: userB, Member: memA, Unlinked: memA2, LinkedPatient: patKen,
		Revoke: func(t *testing.T) {
			if err := e.svc.Unlink(t.Context(), app(userA), memA, v.ID); err != nil {
				t.Fatal(err)
			}
		}})
}

func TestLinkAtCheckIn(t *testing.T) {
	e := newEnv(t)
	// Consent is required, for an existing patient as for a new one.
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{PatientID: patKen}); !errors.Is(err, domain.ErrConsentRequired) {
		t.Errorf("no consent: %v", err)
	}
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{Create: &domain.PatientInput{FullName: "X"}}); !errors.Is(err, domain.ErrConsentRequired) {
		t.Errorf("no consent on create: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{Consent: true}); !errors.As(err, &ve) {
		t.Errorf("neither: %v", err)
	}
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{Consent: true, PatientID: patKen, Create: &domain.PatientInput{}}); !errors.As(err, &ve) {
		t.Errorf("both: %v", err)
	}
	for _, c := range []struct {
		who  authctx.Principal
		id   string
		want error
	}{{app(userA), apptID, domain.ErrForbidden}, {desk("pharmacist"), apptID, domain.ErrForbidden}, {desk("staff"), "a2000000-0000-4000-8000-000000000009", domain.ErrAppointmentNotFound}, {desk("staff"), "nope", domain.ErrAppointmentNotFound}} {
		if _, err := e.svc.LinkAppointment(t.Context(), c.who, c.id, service.LinkAppointmentInput{PatientID: patKen, Consent: true}); !errors.Is(err, c.want) {
			t.Errorf("%v %s: %v", c.who.Role, c.id, err)
		}
	}
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{PatientID: patOther, Consent: true}); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("another facility's patient: %v", err)
	}
	res, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{PatientID: patKen, Consent: true})
	if err != nil || res.PatientID != patKen || res.LinkID == "" || e.appt.set[apptID] != patKen {
		t.Fatalf("link: %+v %v", res, err)
	}
	if got, _ := e.mem.AsResolver().PatientsFor(t.Context(), userA, memA); len(got) != 1 {
		t.Errorf("the booking account now reads the record: %v", got)
	}
	last := e.audit.Entries[len(e.audit.Entries)-1]
	if last.Action != "patient_link.create" || last.ActorID != staffID || fmt.Sprint(last.Metadata["created_via"]) != "check_in" {
		t.Errorf("audit: %+v", last)
	}
	// A record linked to an account cannot be linked to another booking's member.
	e.appt.facts["a1000000-0000-4000-8000-000000000002"] = domain.VisitFacts{ID: "a1000000-0000-4000-8000-000000000002", FamilyMemberID: memB, BookedByUserID: userB}
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), "a1000000-0000-4000-8000-000000000002", service.LinkAppointmentInput{PatientID: patKen, Consent: true}); !errors.Is(err, domain.ErrPatientAlreadyLinked) {
		t.Errorf("already linked: %v", err)
	}
	// A staff-made booking has no family member to link.
	e.appt.facts["a1000000-0000-4000-8000-000000000003"] = domain.VisitFacts{ID: "a1000000-0000-4000-8000-000000000003"}
	if _, err := e.svc.LinkAppointment(t.Context(), desk("staff"), "a1000000-0000-4000-8000-000000000003", service.LinkAppointmentInput{PatientID: patKen, Consent: true}); !errors.Is(err, domain.ErrNoFamilyMember) {
		t.Errorf("no member: %v", err)
	}
}

func TestLinkAtCheckInCreatesTheRecordAndUndoesOnFailure(t *testing.T) {
	e := newEnv(t)
	in := service.LinkAppointmentInput{Consent: true, Create: &domain.PatientInput{FullName: "Salsabila Nur", Sex: "F", BirthDate: "2024-07-14", Phone: "0812"}}
	res, err := e.svc.LinkAppointment(t.Context(), desk("staff"), apptID, in)
	if err != nil || len(e.pats.created) != 1 || res.PatientID == "" {
		t.Fatalf("create: %+v %v", res, err)
	}
	// If the appointment cannot be updated the link is undone, so no link exists without the visit showing it.
	e2 := newEnv(t)
	e2.appt.fail = errors.New("db down")
	if _, err := e2.svc.LinkAppointment(t.Context(), desk("staff"), apptID, service.LinkAppointmentInput{PatientID: patKen, Consent: true}); err == nil {
		t.Fatal("expected the failure")
	}
	if linked, _ := e2.svc.Linked(t.Context(), facA, patKen); linked {
		t.Error("link left behind")
	}
}
