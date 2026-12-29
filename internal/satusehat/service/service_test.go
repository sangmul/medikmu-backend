package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
	"github.com/sangmul/medikmu-backend/internal/satusehat/service"
)

const (
	fac      = "fac-1"
	doctorID = "11111111-1111-4111-8111-111111111111"
	patID    = "33333333-3333-4333-8333-333333333333"
)

var (
	adminP  = authctx.Principal{UserID: "u-admin", FacilityID: fac, Role: "admin"}
	doctorP = authctx.Principal{UserID: "u-doc", FacilityID: fac, Role: "doctor"}
	key     = bytes.Repeat([]byte{7}, 32)
	t0      = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
)

type job struct {
	domain.Job
	status, code string
	next         time.Time
	enc          string
}

type fakeStore struct {
	conn    *domain.Connection
	sealed  []byte
	docNIK  map[string][]byte
	docIHS  map[string]string
	locID   string
	kycs    int
	patNIK  string
	jobs    []*job
	visits  map[string]domain.Visit
	ihs     map[string]string
	pending []string // appointments the next Enqueue adds
}

func newStore() *fakeStore {
	return &fakeStore{visits: map[string]domain.Visit{}, ihs: map[string]string{}, docNIK: map[string][]byte{}, docIHS: map[string]string{}}
}

func (f *fakeStore) Practitioners(context.Context, string) ([]domain.Practitioner, error) {
	return []domain.Practitioner{{UserID: doctorID, Name: "dr. Uji", HasNIK: f.docNIK[doctorID] != nil, IHS: f.docIHS[doctorID]}}, nil
}
func (f *fakeStore) SavePractitionerNIK(_ context.Context, _, userID string, enc []byte) error {
	if userID != doctorID {
		return domain.ErrNotFound
	}
	f.docNIK[userID], f.docIHS[userID] = enc, ""
	return nil
}
func (f *fakeStore) PractitionerNIK(_ context.Context, _, userID string) ([]byte, string, error) {
	if f.docNIK[userID] == nil {
		return nil, "", domain.ErrNotFound
	}
	return f.docNIK[userID], f.docIHS[userID], nil
}
func (f *fakeStore) SavePractitionerIHS(_ context.Context, _, userID, ihs string) error {
	f.docIHS[userID] = ihs
	return nil
}
func (f *fakeStore) Location(context.Context, string) (domain.Location, error) {
	return domain.Location{ID: f.locID, Name: "Praktik Uji"}, nil
}
func (f *fakeStore) PatientIdentity(_ context.Context, _, patientID string) (string, string, error) {
	if patientID != patID {
		return "", "", domain.ErrNotFound
	}
	return "Budi Uji", f.patNIK, nil
}
func (f *fakeStore) UserName(context.Context, string, string) (string, error) { return "dr. Rina", nil }
func (f *fakeStore) SaveKYCSession(context.Context, string, string, string, string, []byte, time.Time) error {
	f.kycs++
	return nil
}
func (f *fakeStore) SaveLocationID(_ context.Context, _, id string) error { f.locID = id; return nil }

func (f *fakeStore) Connection(context.Context, string) (domain.Connection, []byte, error) {
	if f.conn == nil {
		return domain.Connection{}, nil, domain.ErrNotConnected
	}
	return *f.conn, f.sealed, nil
}
func (f *fakeStore) SaveConnection(_ context.Context, c domain.Connection, s []byte, _ string) error {
	f.conn, f.sealed = &c, s
	return nil
}
func (f *fakeStore) RecordCheck(_ context.Context, _ string, ok bool, at time.Time) error {
	f.conn.LastCheckOK, f.conn.LastCheckAt = &ok, &at
	return nil
}
func (f *fakeStore) Enqueue(context.Context, string, int) (int, error) {
	n := len(f.pending)
	for _, a := range f.pending {
		f.jobs = append(f.jobs, &job{Job: domain.Job{ID: "job-" + a, FacilityID: fac, AppointmentID: a}, status: domain.StatusPending})
	}
	f.pending = nil
	return n, nil
}
func (f *fakeStore) Claim(context.Context, string, int, time.Duration) ([]domain.Job, error) {
	var out []domain.Job
	for _, j := range f.jobs {
		if j.status == domain.StatusPending && !j.next.After(t0) {
			out = append(out, j.Job)
		}
	}
	return out, nil
}
func (f *fakeStore) Visit(_ context.Context, _, a string) (domain.Visit, error) {
	return f.visits[a], nil
}
func (f *fakeStore) IHS(_ context.Context, _, p string) (string, error) { return f.ihs[p], nil }
func (f *fakeStore) SaveIHS(_ context.Context, _, p, ihs string) error  { f.ihs[p] = ihs; return nil }
func (f *fakeStore) find(id string) *job {
	for _, j := range f.jobs {
		if j.ID == id {
			return j
		}
	}
	panic("no job " + id)
}
func (f *fakeStore) MarkSent(_ context.Context, id, enc string) error {
	j := f.find(id)
	j.status, j.enc = domain.StatusSent, enc
	return nil
}
func (f *fakeStore) MarkRetry(_ context.Context, id, code string, after time.Duration) error {
	j := f.find(id)
	j.Attempts++
	j.code, j.next = code, t0.Add(after)
	return nil
}
func (f *fakeStore) MarkFailed(_ context.Context, id, code string) error {
	j := f.find(id)
	j.status, j.code = domain.StatusFailed, code
	return nil
}
func (f *fakeStore) QueueCounts(context.Context, string) (domain.Queue, error) {
	var q domain.Queue
	for _, j := range f.jobs {
		switch j.status {
		case domain.StatusPending:
			q.Pending++
		case domain.StatusSent:
			q.Sent++
		case domain.StatusFailed:
			q.Failed++
		}
	}
	return q, nil
}
func (f *fakeStore) Failures(context.Context, string, int) ([]domain.Failure, error) { return nil, nil }
func (f *fakeStore) RecentSent(context.Context, string, int) ([]domain.Sent, error) {
	var out []domain.Sent
	for _, j := range f.jobs {
		if j.status == domain.StatusSent {
			out = append(out, domain.Sent{AppointmentID: j.AppointmentID, EncounterID: j.enc, At: t0})
		}
	}
	return out, nil
}
func (f *fakeStore) RetryFailed(context.Context, string) (int, error) {
	n := 0
	for _, j := range f.jobs {
		if j.status == domain.StatusFailed {
			j.status, j.Attempts, n = domain.StatusPending, 0, n+1
		}
	}
	return n, nil
}
func (f *fakeStore) FacilitiesWithWork(context.Context) ([]string, error) { return []string{fac}, nil }

type fakeGW struct {
	kycErr                                       error
	kycNIK, kycName, agentNIK, agentName         string
	tokenErr, findErr, submitErr, docErr, locErr error
	finds, submits, docFinds, locCreates         int
	docNIK                                       string
	creds                                        domain.Credentials
	bundle                                       map[string]any
}

func (g *fakeGW) Token(_ context.Context, c domain.Credentials) error { g.creds = c; return g.tokenErr }
func (g *fakeGW) FindPatient(_ context.Context, c domain.Credentials, _ string) (string, error) {
	g.finds++
	g.creds = c
	return "P-IHS-1", g.findErr
}
func (g *fakeGW) FindPractitioner(_ context.Context, _ domain.Credentials, nik string) (string, error) {
	g.docFinds++
	g.docNIK = nik
	return "PRAC-IHS-1", g.docErr
}
func (g *fakeGW) CreateLocation(context.Context, domain.Credentials, string, string) (string, error) {
	g.locCreates++
	return "LOC-1", g.locErr
}
func (g *fakeGW) KYCChallenge(_ context.Context, _ domain.Credentials, nik, name string) (domain.KYCChallenge, error) {
	g.kycNIK, g.kycName = nik, name
	return domain.KYCChallenge{IHS: "P-IHS-9", Code: "804821", Expires: t0.Add(5 * time.Minute)}, g.kycErr
}
func (g *fakeGW) KYCValidationURL(_ context.Context, _ domain.Credentials, name, nik string) (string, error) {
	g.agentName, g.agentNIK = name, nik
	return "https://example.test/validation-web/tok", nil
}
func (g *fakeGW) Submit(_ context.Context, _ domain.Credentials, b map[string]any) (string, error) {
	g.submits++
	g.bundle = b
	return "enc-9", g.submitErr
}

func setup(t *testing.T) (*service.Service, *fakeStore, *fakeGW, *audit.Memory) {
	t.Helper()
	st, gw, rec := newStore(), &fakeGW{}, &audit.Memory{}
	return service.New(st, gw, rec, service.WithKey(key), service.WithClock(func() time.Time { return t0 })), st, gw, rec
}

func save(t *testing.T, s *service.Service, enabled bool) {
	t.Helper()
	if _, err := s.Save(context.Background(), adminP, service.Input{OrganizationID: "org-100", ClientID: "client-1", ClientSecret: "s3cret-value", Enabled: enabled}); err != nil {
		t.Fatal(err)
	}
}

func TestSave(t *testing.T) {
	ctx := context.Background()
	s, st, gw, rec := setup(t)
	in := service.Input{OrganizationID: "org-100", ClientID: "client-1", ClientSecret: "s3cret-value", Enabled: true}

	if _, err := s.Save(ctx, doctorP, in); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("a doctor must not manage the connection: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := s.Save(ctx, adminP, service.Input{OrganizationID: "x", ClientID: ""}); !errors.As(err, &ve) || len(ve.Fields) != 3 {
		t.Fatalf("validation: %v", err)
	}
	v, err := s.Save(ctx, adminP, in)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(st.sealed, []byte("s3cret-value")) {
		t.Fatal("the secret is stored in plain text")
	}
	if !v.Connected || !v.Enabled || v.EnabledSince == nil || !v.EnabledSince.Equal(t0) {
		t.Fatalf("view: %+v", v)
	}
	// An empty secret keeps the stored one and does not move enabled_since.
	later := service.Input{OrganizationID: "org-100", ClientID: "client-1", Enabled: true}
	if _, err := s.Save(ctx, adminP, later); err != nil {
		t.Fatal(err)
	}
	if code, err := s.Test(ctx, adminP); err != nil || code != "" || gw.creds.ClientSecret != "s3cret-value" {
		t.Fatalf("test with the kept secret: %q %v %q", code, err, gw.creds.ClientSecret)
	}
	for _, e := range rec.Entries {
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), "s3cret-value") {
			t.Fatalf("the audit log carries the secret: %s", raw)
		}
	}
}

func TestTestRecordsOutcome(t *testing.T) {
	ctx := context.Background()
	s, st, gw, _ := setup(t)
	if _, err := s.Test(ctx, adminP); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("not connected: %v", err)
	}
	save(t, s, false)
	gw.tokenErr = &domain.GatewayError{Code: domain.CodeAuthFailed}
	if code, err := s.Test(ctx, adminP); err != nil || code != domain.CodeAuthFailed || st.conn.LastCheckOK == nil || *st.conn.LastCheckOK {
		t.Fatalf("refused: %q %v", code, err)
	}
	gw.tokenErr = nil
	if code, err := s.Test(ctx, adminP); err != nil || code != "" || !*st.conn.LastCheckOK {
		t.Fatalf("accepted: %q %v", code, err)
	}
}

func visit() domain.Visit {
	end := t0.Add(-time.Hour)
	return domain.Visit{AppointmentID: "apt-1", PatientID: "pat-1", DoctorID: doctorID, NIK: "3174010101200001", Start: end.Add(-20 * time.Minute), End: &end,
		Diagnoses: []domain.Diagnosis{{ID: "d1", Code: "J00"}, {ID: "d2", Code: "R50.9"}}}
}

func TestSyncSendsVisit(t *testing.T) {
	ctx := context.Background()
	s, st, gw, rec := setup(t)
	save(t, s, true)
	if err := s.SavePractitionerNIK(ctx, adminP, doctorID, "7209-0612 1190 0001"); err != nil {
		t.Fatal(err)
	}
	st.visits["apt-1"] = visit()
	st.pending = []string{"apt-1"}

	res, err := s.SyncNow(ctx, adminP)
	if err != nil || res.Queued != 1 || res.Sent != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if st.find("job-apt-1").enc != "enc-9" || st.ihs["pat-1"] != "P-IHS-1" {
		t.Fatalf("job or ihs not saved: %+v %v", st.find("job-apt-1"), st.ihs)
	}
	raw, _ := json.Marshal(gw.bundle)
	body := string(raw)
	for _, want := range []string{`"type":"transaction"`, `Patient/P-IHS-1`, `Practitioner/PRAC-IHS-1`, `Location/LOC-1`, `"code":"ATND"`, `"rank":2`, `Organization/org-100`, `"code":"J00"`, `"code":"R50.9"`, `"resourceType":"Encounter"`} {
		if !strings.Contains(body, want) {
			t.Errorf("bundle lacks %s: %s", want, body)
		}
	}
	if strings.Contains(body, "3174010101200001") || strings.Contains(body, "7209061211900001") {
		t.Errorf("a NIK must not be in the bundle")
	}
	if gw.docNIK != "7209061211900001" {
		t.Errorf("the practitioner is looked up by the digits of the NIK, got %q", gw.docNIK)
	}
	entries := gw.bundle["entry"].([]any)
	encRes := entries[0].(map[string]any)["resource"].(map[string]any)
	dxs := encRes["diagnosis"].([]any)
	if len(dxs) != 2 {
		t.Fatalf("the encounter must point at both diagnoses: %v", dxs)
	}
	for i, d := range dxs {
		if ref := d.(map[string]any)["condition"].(map[string]any)["reference"]; ref != entries[i+1].(map[string]any)["fullUrl"] {
			t.Errorf("diagnosis %d points at %v, not at its condition", i, ref)
		}
	}
	if len(entries) != 3 {
		t.Fatalf("want an encounter and two conditions, got %d", len(entries))
	}
	encURL := entries[0].(map[string]any)["fullUrl"].(string)
	for _, e := range entries[1:] {
		ref := e.(map[string]any)["resource"].(map[string]any)["encounter"].(map[string]any)["reference"]
		if ref != encURL {
			t.Errorf("a condition points at %v, not at its encounter %s", ref, encURL)
		}
	}
	var sends int
	for _, e := range rec.Entries {
		if e.Action == "satusehat.send" {
			sends++
			if e.Metadata["patient_id"] != "pat-1" || e.Metadata["appointment_id"] != "apt-1" {
				t.Errorf("audit metadata: %v", e.Metadata)
			}
		}
	}
	if sends != 1 {
		t.Fatalf("want one send audit row, got %d", sends)
	}
	if v, err := s.View(ctx, adminP); err != nil || len(v.Recent) != 1 || v.Recent[0].EncounterID != "enc-9" || v.Recent[0].AppointmentID != "apt-1" {
		t.Fatalf("recent: %+v %v", v.Recent, err)
	}
	// Sent once only, and the patient, the doctor and the location are looked up or created once.
	if res, _ := s.SyncNow(ctx, adminP); res.Sent != 0 || gw.submits != 1 || gw.finds != 1 || gw.docFinds != 1 || gw.locCreates != 1 {
		t.Fatalf("resend: %+v submits=%d finds=%d", res, gw.submits, gw.finds)
	}
}

func TestSyncDisabledDoesNothing(t *testing.T) {
	s, st, gw, _ := setup(t)
	save(t, s, false)
	st.pending = []string{"apt-1"}
	res, err := s.SyncNow(context.Background(), adminP)
	if err != nil || res != (service.Result{}) || gw.submits != 0 || len(st.jobs) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestFailures(t *testing.T) {
	ctx := context.Background()
	s, st, gw, _ := setup(t)
	save(t, s, true)
	_ = s.SavePractitionerNIK(ctx, adminP, doctorID, "7209061211900001")
	st.visits["apt-1"] = visit()
	st.pending = []string{"apt-1"}

	// An unknown patient fails at once: waiting will not create the person.
	gw.findErr = &domain.GatewayError{Code: domain.CodePatientNotFound}
	if res, _ := s.SyncNow(ctx, adminP); res.Failed != 1 || st.find("job-apt-1").code != domain.CodePatientNotFound || st.find("job-apt-1").status != domain.StatusFailed {
		t.Fatalf("%+v %+v", res, st.find("job-apt-1"))
	}
	if n, err := s.Retry(ctx, adminP); err != nil || n != 1 {
		t.Fatalf("retry: %d %v", n, err)
	}

	// An unavailable platform is retried with a growing wait, then given up on.
	gw.findErr = nil
	gw.submitErr = &domain.GatewayError{Code: domain.CodeUnavailable, Retryable: true}
	j := st.find("job-apt-1")
	if res, _ := s.SyncNow(ctx, adminP); res.Retrying != 1 || j.status != domain.StatusPending || !j.next.After(t0) {
		t.Fatalf("first failure should wait: %+v %+v", res, j)
	}
	for i := 0; i < domain.MaxAttempts; i++ {
		j.next = t0
		_, _ = s.SyncNow(ctx, adminP)
	}
	if j.status != domain.StatusFailed || j.code != domain.CodeUnavailable {
		t.Fatalf("should give up after %d attempts: %+v", domain.MaxAttempts, j)
	}
}

func TestAuditFailureStopsTheSend(t *testing.T) {
	s, st, gw, rec := setup(t)
	save(t, s, true)
	if err := s.SavePractitionerNIK(context.Background(), adminP, doctorID, "7209061211900001"); err != nil {
		t.Fatal(err)
	}
	st.visits["apt-1"] = visit()
	st.pending = []string{"apt-1"}
	rec.Err = errors.New("audit down")
	_, _ = s.SyncNow(context.Background(), adminP)
	if gw.submits != 0 {
		t.Fatal("data left the system without an audit row")
	}
}

func TestNoKey(t *testing.T) {
	st := newStore()
	s := service.New(st, &fakeGW{}, &audit.Memory{})
	_, err := s.Save(context.Background(), adminP, service.Input{OrganizationID: "org-100", ClientID: "client-1", ClientSecret: "abcdefgh"})
	if !errors.Is(err, domain.ErrNoEncryptionKey) {
		t.Fatalf("want ErrNoEncryptionKey, got %v", err)
	}
}

func TestPractitioner(t *testing.T) {
	ctx := context.Background()
	s, st, _, rec := setup(t)
	if err := s.SavePractitionerNIK(ctx, doctorP, doctorID, "7209061211900001"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("a doctor must not set NIKs: %v", err)
	}
	var ve *domain.ValidationError
	if err := s.SavePractitionerNIK(ctx, adminP, doctorID, "123"); !errors.As(err, &ve) {
		t.Fatalf("a short NIK: %v", err)
	}
	if err := s.SavePractitionerNIK(ctx, adminP, "22222222-2222-4222-8222-222222222222", "7209061211900001"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("someone who is not a doctor of the facility: %v", err)
	}
	if err := s.SavePractitionerNIK(ctx, adminP, "not-an-id", "7209061211900001"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("a bad id: %v", err)
	}
	if err := s.SavePractitionerNIK(ctx, adminP, doctorID, "7209061211900001"); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(st.docNIK[doctorID], []byte("7209061211900001")) {
		t.Fatal("the NIK is stored in plain text")
	}
	ps, err := s.Practitioners(ctx, adminP)
	if err != nil || len(ps) != 1 || !ps[0].HasNIK {
		t.Fatalf("%+v %v", ps, err)
	}
	for _, e := range rec.Entries {
		if raw, _ := json.Marshal(e); strings.Contains(string(raw), "7209061211900001") {
			t.Fatalf("the audit log carries the NIK: %s", raw)
		}
	}
}

func TestVisitWithoutDoctorNIKFailsWithACode(t *testing.T) {
	ctx := context.Background()
	s, st, gw, _ := setup(t)
	save(t, s, true)
	st.visits["apt-1"] = visit()
	st.pending = []string{"apt-1"}
	if res, _ := s.SyncNow(ctx, adminP); res.Failed != 1 || st.find("job-apt-1").code != domain.CodePractitionerMissing || gw.submits != 0 {
		t.Fatalf("%+v %+v", res, st.find("job-apt-1"))
	}
	// Once the NIK is saved the admin can retry the visit.
	if err := s.SavePractitionerNIK(ctx, adminP, doctorID, "7209061211900001"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Retry(ctx, adminP); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.SyncNow(ctx, adminP); res.Sent != 1 {
		t.Fatalf("after the NIK: %+v", res)
	}
	// An unknown practitioner fails at once with its own code.
	st2 := newStore()
	s2 := service.New(st2, gw, &audit.Memory{}, service.WithKey(key), service.WithClock(func() time.Time { return t0 }))
	save(t, s2, true)
	st2.visits["apt-1"] = visit()
	st2.pending = []string{"apt-1"}
	_ = s2.SavePractitionerNIK(ctx, adminP, doctorID, "7209061211900002")
	gw.docErr = &domain.GatewayError{Code: domain.CodePractitionerNotFound}
	if res, _ := s2.SyncNow(ctx, adminP); res.Failed != 1 || st2.find("job-apt-1").code != domain.CodePractitionerNotFound {
		t.Fatalf("%+v", st2.find("job-apt-1"))
	}
}

func TestBundlePeriodNeverEndsBeforeItStarts(t *testing.T) {
	v := visit()
	early := v.Start.Add(-20 * time.Minute)
	v.End = &early
	b, _ := json.Marshal(service.Bundle(service.Refs{OrgID: "org", PatientIHS: "P", PractitionerIHS: "D", LocationID: "L"}, v))
	want := `"period":{"end":"` + v.Start.UTC().Format(time.RFC3339) + `","start":"` + v.Start.UTC().Format(time.RFC3339) + `"}`
	if !strings.Contains(string(b), want) {
		t.Fatalf("period not clamped, want %s in %s", want, b)
	}
}

func TestStartKYC(t *testing.T) {
	ctx := context.Background()
	s, st, gw, rec := setup(t)
	if _, err := s.StartKYC(ctx, adminP, patID); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("not connected: %v", err)
	}
	save(t, s, false)
	if _, err := s.StartKYC(ctx, authctx.Principal{UserID: "u", FacilityID: fac, Role: "nurse"}, patID); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("a nurse: %v", err)
	}
	if _, err := s.StartKYC(ctx, adminP, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := s.StartKYC(ctx, adminP, "44444444-4444-4444-8444-444444444444"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another facility's patient: %v", err)
	}
	if _, err := s.StartKYC(ctx, adminP, patID); !errors.Is(err, domain.ErrPatientNoNIK) {
		t.Fatalf("patient without NIK: %v", err)
	}
	st.patNIK = "3174011003220001"
	if _, err := s.StartKYC(ctx, adminP, patID); !errors.Is(err, domain.ErrOperatorNoNIK) {
		t.Fatalf("operator without NIK: %v", err)
	}
	op := authctx.Principal{UserID: doctorID, FacilityID: fac, Role: "doctor"}
	if err := s.SavePractitionerNIK(ctx, adminP, doctorID, "7209061211900001"); err != nil {
		t.Fatal(err)
	}
	if gw.kycNIK != "" {
		t.Fatal("the platform must not be called before the checks pass")
	}
	k, err := s.StartKYC(ctx, op, patID)
	if err != nil || k.Code != "804821" || k.IHS != "P-IHS-9" || k.URL == "" || k.PatientName != "Budi Uji" || !k.Expires.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("%+v %v", k, err)
	}
	if gw.kycNIK != "3174011003220001" || gw.agentNIK != "7209061211900001" || gw.agentName != "dr. Rina" || st.kycs != 1 {
		t.Errorf("sent %q %q %q, saved %d", gw.kycNIK, gw.agentNIK, gw.agentName, st.kycs)
	}
	var audited bool
	for _, e := range rec.Entries {
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), "3174011003220001") || strings.Contains(string(raw), "804821") || strings.Contains(string(raw), "7209061211900001") {
			t.Fatalf("the audit log carries a NIK or the code: %s", raw)
		}
		audited = audited || e.Action == "satusehat.kyc.start"
	}
	if !audited {
		t.Error("no audit entry")
	}
	// A platform failure is passed on as a gateway error, and nothing is saved.
	gw.kycErr = &domain.GatewayError{Code: domain.CodeUnavailable, Retryable: true}
	var ge *domain.GatewayError
	if _, err := s.StartKYC(ctx, op, patID); !errors.As(err, &ge) || st.kycs != 1 {
		t.Fatalf("%v saved=%d", err, st.kycs)
	}
	// Fail closed when the audit cannot be written.
	gw.kycErr = nil
	gw.kycNIK = ""
	rec.Err = errors.New("audit down")
	if _, err := s.StartKYC(ctx, op, patID); err == nil || gw.kycNIK != "" {
		t.Fatalf("sent without an audit entry: %v", err)
	}
}
