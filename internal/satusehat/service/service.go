// Package service holds the SATUSEHAT connector's use cases: the facility admin manages the connection; a worker sends finished
// visits (an Encounter and its coded diagnoses) to the national platform through an outbox with retries.
package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
)

const (
	batch      = 20
	lease      = 3 * time.Minute
	enqueueCap = 500
)

// backoff is the wait before the nth retry of an unavailable platform.
var backoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

// Service is the SATUSEHAT service.
type Service struct {
	store domain.Store
	gw    domain.Gateway
	audit audit.Recorder
	key   []byte
	now   func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithKey sets the 32-byte key that seals client secrets. Without it no connection can be saved or used.
func WithKey(key []byte) Option { return func(s *Service) { s.key = key } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service.
func New(store domain.Store, gw domain.Gateway, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, gw: gw, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func admin(who authctx.Principal) error {
	if !who.HasFacility() || who.Role != "admin" {
		return domain.ErrForbidden
	}
	return nil
}

func (s *Service) record(ctx context.Context, facilityID, actorID, action string, meta map[string]any) error {
	return s.audit.Record(ctx, audit.Entry{FacilityID: facilityID, ActorID: actorID, Action: action, Resource: "satusehat", Metadata: meta})
}

// ---- sealing ----

func (s *Service) gcm() (cipher.AEAD, error) {
	if len(s.key) != 32 {
		return nil, domain.ErrNoEncryptionKey
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, fmt.Errorf("satusehat cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

func aad(facilityID string) []byte { return []byte("satusehat|" + facilityID) }

// nikAAD binds a sealed doctor NIK to its facility and doctor, so it cannot be moved to another row.
func nikAAD(facilityID, userID string) []byte {
	return []byte("satusehat-nik|" + facilityID + "|" + userID)
}

func (s *Service) seal(facilityID, secret string) ([]byte, error) {
	return s.sealWith(aad(facilityID), secret)
}

func (s *Service) open(facilityID string, sealed []byte) (string, error) {
	return s.openWith(aad(facilityID), sealed)
}

func (s *Service) sealWith(ad []byte, secret string) ([]byte, error) {
	g, err := s.gcm()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("satusehat nonce: %w", err)
	}
	return g.Seal(nonce, nonce, []byte(secret), ad), nil
}

func (s *Service) openWith(ad []byte, sealed []byte) (string, error) {
	g, err := s.gcm()
	if err != nil {
		return "", err
	}
	if len(sealed) < g.NonceSize() {
		return "", fmt.Errorf("satusehat sealed secret too short")
	}
	raw, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], ad)
	if err != nil {
		return "", fmt.Errorf("satusehat open secret: %w", err)
	}
	return string(raw), nil
}

// ---- admin use cases ----

// View is the connection as the admin sees it. The secret is never part of it.
type View struct {
	Connected bool
	domain.Connection
	Queue    domain.Queue
	Failures []domain.Failure
	Recent   []domain.Sent
}

// Input is what an admin saves. An empty ClientSecret keeps the stored one.
type Input struct {
	OrganizationID, ClientID, ClientSecret string
	Enabled                                bool
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9._-]{3,128}$`)

func (in Input) validate(hasSecret bool) error {
	f := map[string]string{}
	if !idRe.MatchString(in.OrganizationID) {
		f["organization_id"] = "the organisation id from the SATUSEHAT portal"
	}
	if !idRe.MatchString(in.ClientID) {
		f["client_id"] = "the client id from the SATUSEHAT portal"
	}
	switch {
	case in.ClientSecret == "" && !hasSecret:
		f["client_secret"] = "required"
	case len(in.ClientSecret) > 256 || strings.ContainsAny(in.ClientSecret, " \t\r\n"):
		f["client_secret"] = "invalid"
	}
	if len(f) > 0 {
		return &domain.ValidationError{Fields: f}
	}
	return nil
}

// Save creates or updates the facility's connection. Admin only. Turning it on starts the clock: only visits finished from now on
// are sent. Audited with ids and the enabled flag only.
func (s *Service) Save(ctx context.Context, who authctx.Principal, in Input) (View, error) {
	if err := admin(who); err != nil {
		return View{}, err
	}
	cur, sealed, err := s.store.Connection(ctx, who.FacilityID)
	hasConn := err == nil
	if err != nil && !errors.Is(err, domain.ErrNotConnected) {
		return View{}, err
	}
	if err := in.validate(hasConn); err != nil {
		return View{}, err
	}
	if in.ClientSecret != "" {
		if sealed, err = s.seal(who.FacilityID, in.ClientSecret); err != nil {
			return View{}, err
		}
	}
	c := domain.Connection{FacilityID: who.FacilityID, OrganizationID: in.OrganizationID, ClientID: in.ClientID, Enabled: in.Enabled, EnabledSince: cur.EnabledSince}
	if in.Enabled && (!hasConn || !cur.Enabled || cur.EnabledSince == nil) {
		t := s.now()
		c.EnabledSince = &t
	}
	if err := s.store.SaveConnection(ctx, c, sealed, who.UserID); err != nil {
		return View{}, err
	}
	if err := s.record(ctx, who.FacilityID, who.UserID, "satusehat.connection.save", map[string]any{"enabled": in.Enabled, "secret_changed": in.ClientSecret != ""}); err != nil {
		return View{}, err
	}
	return s.View(ctx, who)
}

// View returns the connection, the queue counts and the latest failures. Admin only.
func (s *Service) View(ctx context.Context, who authctx.Principal) (View, error) {
	if err := admin(who); err != nil {
		return View{}, err
	}
	c, _, err := s.store.Connection(ctx, who.FacilityID)
	if errors.Is(err, domain.ErrNotConnected) {
		return View{}, nil
	}
	if err != nil {
		return View{}, err
	}
	q, err := s.store.QueueCounts(ctx, who.FacilityID)
	if err != nil {
		return View{}, err
	}
	f, err := s.store.Failures(ctx, who.FacilityID, 20)
	if err != nil {
		return View{}, err
	}
	r, err := s.store.RecentSent(ctx, who.FacilityID, 10)
	if err != nil {
		return View{}, err
	}
	return View{Connected: true, Connection: c, Queue: q, Failures: f, Recent: r}, nil
}

func (s *Service) credentials(ctx context.Context, facilityID string) (domain.Credentials, domain.Connection, error) {
	c, sealed, err := s.store.Connection(ctx, facilityID)
	if err != nil {
		return domain.Credentials{}, domain.Connection{}, err
	}
	secret, err := s.open(facilityID, sealed)
	if err != nil {
		return domain.Credentials{}, domain.Connection{}, err
	}
	return domain.Credentials{OrganizationID: c.OrganizationID, ClientID: c.ClientID, ClientSecret: secret}, c, nil
}

// Test asks the platform for a token with the stored credentials and remembers the outcome. Admin only. It returns the gateway
// error code when the platform refuses ("" when it works).
func (s *Service) Test(ctx context.Context, who authctx.Principal) (string, error) {
	if err := admin(who); err != nil {
		return "", err
	}
	cr, _, err := s.credentials(ctx, who.FacilityID)
	if err != nil {
		return "", err
	}
	code := ""
	if err := s.gw.Token(ctx, cr); err != nil {
		var ge *domain.GatewayError
		if !errors.As(err, &ge) {
			return "", err
		}
		code = ge.Code
	}
	if err := s.store.RecordCheck(ctx, who.FacilityID, code == "", s.now()); err != nil {
		return "", err
	}
	if err := s.record(ctx, who.FacilityID, who.UserID, "satusehat.connection.test", map[string]any{"ok": code == ""}); err != nil {
		return "", err
	}
	return code, nil
}

// Retry puts the failed visits of the facility back in the queue. Admin only.
func (s *Service) Retry(ctx context.Context, who authctx.Principal) (int, error) {
	if err := admin(who); err != nil {
		return 0, err
	}
	n, err := s.store.RetryFailed(ctx, who.FacilityID)
	if err != nil {
		return 0, err
	}
	return n, s.record(ctx, who.FacilityID, who.UserID, "satusehat.queue.retry", map[string]any{"count": n})
}

// SyncNow queues and sends the facility's visits right away. Admin only.
func (s *Service) SyncNow(ctx context.Context, who authctx.Principal) (Result, error) {
	if err := admin(who); err != nil {
		return Result{}, err
	}
	r, err := s.syncFacility(ctx, who.FacilityID)
	if errors.Is(err, domain.ErrNotConnected) {
		return Result{}, err
	}
	return r, err
}

// Practitioners lists the doctors of the facility and whether their NIK is saved. Admin only.
func (s *Service) Practitioners(ctx context.Context, who authctx.Principal) ([]domain.Practitioner, error) {
	if err := admin(who); err != nil {
		return nil, err
	}
	return s.store.Practitioners(ctx, who.FacilityID)
}

var (
	nikRe  = regexp.MustCompile(`^[0-9]{16}$`)
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// SavePractitionerNIK saves the NIK SATUSEHAT knows a doctor by, sealed. Admin only; only for a doctor of the facility. Audited with ids
// only. The NIK is never returned.
func (s *Service) SavePractitionerNIK(ctx context.Context, who authctx.Principal, userID, nik string) error {
	if err := admin(who); err != nil {
		return err
	}
	if !uuidRe.MatchString(userID) {
		return domain.ErrNotFound
	}
	nik = strings.NewReplacer(" ", "", "-", "").Replace(nik)
	if !nikRe.MatchString(nik) {
		return &domain.ValidationError{Fields: map[string]string{"nik": "16 digits"}}
	}
	enc, err := s.sealWith(nikAAD(who.FacilityID, userID), nik)
	if err != nil {
		return err
	}
	if err := s.store.SavePractitionerNIK(ctx, who.FacilityID, userID, enc); err != nil {
		return err
	}
	return s.record(ctx, who.FacilityID, who.UserID, "satusehat.practitioner.save", map[string]any{"doctor_id": userID})
}

// practitionerIHS returns the SATUSEHAT id of the visit's doctor, looking it up by NIK the first time.
func (s *Service) practitionerIHS(ctx context.Context, cr domain.Credentials, facilityID, userID string) (string, error) {
	enc, ihs, err := s.store.PractitionerNIK(ctx, facilityID, userID)
	if errors.Is(err, domain.ErrNotFound) {
		return "", &domain.GatewayError{Code: domain.CodePractitionerMissing}
	}
	if err != nil {
		return "", err
	}
	if ihs != "" {
		return ihs, nil
	}
	nik, err := s.openWith(nikAAD(facilityID, userID), enc)
	if err != nil {
		return "", err
	}
	if ihs, err = s.gw.FindPractitioner(ctx, cr, nik); err != nil {
		return "", err
	}
	return ihs, s.store.SavePractitionerIHS(ctx, facilityID, userID, ihs)
}

// location returns the facility's Location at SATUSEHAT, registering it the first time.
func (s *Service) location(ctx context.Context, cr domain.Credentials, facilityID string) (domain.Location, error) {
	l, err := s.store.Location(ctx, facilityID)
	if err != nil || l.ID != "" {
		return l, err
	}
	if l.ID, err = s.gw.CreateLocation(ctx, cr, facilityID, l.Name); err != nil {
		return l, err
	}
	return l, s.store.SaveLocationID(ctx, facilityID, l.ID)
}

// KYC is what staff need to verify a patient's identity at SATUSEHAT: the code the patient finds in SATUSEHAT Mobile, and the
// platform's verification page to embed.
type KYC struct {
	PatientName, IHS, Code, URL string
	Expires                     time.Time
}

// kycAAD binds a sealed code to its facility and patient.
func kycAAD(facilityID, patientID string) []byte {
	return []byte("satusehat-kyc|" + facilityID + "|" + patientID)
}

// StartKYC begins an identity verification of a patient at SATUSEHAT. Admin or doctor. The operator is the caller, who needs a NIK
// saved under Doctors; the patient needs a NIK. The disclosure is audited (ids only) before anything leaves; the code is kept sealed.
func (s *Service) StartKYC(ctx context.Context, who authctx.Principal, patientID string) (KYC, error) {
	if !who.HasFacility() || (who.Role != "admin" && who.Role != "doctor") {
		return KYC{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return KYC{}, domain.ErrNotFound
	}
	cr, _, err := s.credentials(ctx, who.FacilityID)
	if err != nil {
		return KYC{}, err
	}
	name, nik, err := s.store.PatientIdentity(ctx, who.FacilityID, patientID)
	if err != nil {
		return KYC{}, err
	}
	if nik == "" {
		return KYC{}, domain.ErrPatientNoNIK
	}
	enc, _, err := s.store.PractitionerNIK(ctx, who.FacilityID, who.UserID)
	if errors.Is(err, domain.ErrNotFound) {
		return KYC{}, domain.ErrOperatorNoNIK
	}
	if err != nil {
		return KYC{}, err
	}
	agentNIK, err := s.openWith(nikAAD(who.FacilityID, who.UserID), enc)
	if err != nil {
		return KYC{}, err
	}
	agentName, err := s.store.UserName(ctx, who.FacilityID, who.UserID)
	if err != nil {
		return KYC{}, err
	}
	if err := s.record(ctx, who.FacilityID, who.UserID, "satusehat.kyc.start", map[string]any{"patient_id": patientID}); err != nil {
		return KYC{}, fmt.Errorf("satusehat kyc audit: %w", err)
	}
	ch, err := s.gw.KYCChallenge(ctx, cr, nik, name)
	if err != nil {
		return KYC{}, err
	}
	url, err := s.gw.KYCValidationURL(ctx, cr, agentName, agentNIK)
	if err != nil {
		return KYC{}, err
	}
	sealed, err := s.sealWith(kycAAD(who.FacilityID, patientID), ch.Code)
	if err != nil {
		return KYC{}, err
	}
	if err := s.store.SaveKYCSession(ctx, who.FacilityID, patientID, who.UserID, ch.IHS, sealed, ch.Expires); err != nil {
		return KYC{}, err
	}
	return KYC{PatientName: name, IHS: ch.IHS, Code: ch.Code, URL: url, Expires: ch.Expires}, nil
}

// ---- worker ----

// Result counts what one sync did.
type Result struct{ Queued, Sent, Failed, Retrying int }

// Run syncs every facility with work until ctx ends, once a minute.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ids, err := s.store.FacilitiesWithWork(ctx)
			if err != nil {
				slog.Error("satusehat: list facilities failed", "error", err)
				continue
			}
			for _, id := range ids {
				if _, err := s.syncFacility(ctx, id); err != nil && !errors.Is(err, domain.ErrNotConnected) {
					slog.Error("satusehat: sync failed", "facility_id", id, "error", err)
				}
			}
		}
	}
}

func (s *Service) syncFacility(ctx context.Context, facilityID string) (Result, error) {
	var res Result
	cr, conn, err := s.credentials(ctx, facilityID)
	if err != nil {
		return res, err
	}
	if !conn.Enabled {
		return res, nil
	}
	if res.Queued, err = s.store.Enqueue(ctx, facilityID, enqueueCap); err != nil {
		return res, err
	}
	jobs, err := s.store.Claim(ctx, facilityID, batch, lease)
	if err != nil {
		return res, err
	}
	for _, j := range jobs {
		switch out := s.send(ctx, cr, j); out {
		case outcomeSent:
			res.Sent++
		case outcomeFailed:
			res.Failed++
		case outcomeRetry:
			res.Retrying++
		}
	}
	return res, nil
}

type outcome int

const (
	outcomeSent outcome = iota
	outcomeRetry
	outcomeFailed
)

func (s *Service) send(ctx context.Context, cr domain.Credentials, j domain.Job) outcome {
	code, retry := s.attempt(ctx, cr, j)
	switch {
	case code == "":
		return outcomeSent
	case retry && j.Attempts+1 < domain.MaxAttempts:
		wait := backoff[min(j.Attempts, len(backoff)-1)]
		if err := s.store.MarkRetry(ctx, j.ID, code, wait); err != nil {
			slog.Error("satusehat: mark retry failed", "job_id", j.ID, "error", err)
		}
		return outcomeRetry
	default:
		if err := s.store.MarkFailed(ctx, j.ID, code); err != nil {
			slog.Error("satusehat: mark failed failed", "job_id", j.ID, "error", err)
		}
		return outcomeFailed
	}
}

// attempt sends one visit. It returns an error code ("" on success) and whether trying again later can help. Only ids are logged.
func (s *Service) attempt(ctx context.Context, cr domain.Credentials, j domain.Job) (string, bool) {
	v, err := s.store.Visit(ctx, j.FacilityID, j.AppointmentID)
	if err != nil {
		slog.Error("satusehat: load visit failed", "job_id", j.ID, "error", err)
		return domain.CodeUnavailable, true
	}
	ihs, err := s.store.IHS(ctx, j.FacilityID, v.PatientID)
	if err != nil {
		slog.Error("satusehat: load ihs failed", "job_id", j.ID, "error", err)
		return domain.CodeUnavailable, true
	}
	if ihs == "" {
		if ihs, err = s.gw.FindPatient(ctx, cr, v.NIK); err != nil {
			return gatewayCode(j, err)
		}
		if err := s.store.SaveIHS(ctx, j.FacilityID, v.PatientID, ihs); err != nil {
			slog.Error("satusehat: save ihs failed", "job_id", j.ID, "error", err)
			return domain.CodeUnavailable, true
		}
	}
	doctor, err := s.practitionerIHS(ctx, cr, j.FacilityID, v.DoctorID)
	if err != nil {
		return gatewayCode(j, err)
	}
	loc, err := s.location(ctx, cr, j.FacilityID)
	if err != nil {
		return gatewayCode(j, err)
	}
	// Fail closed: the disclosure is on record before the data leaves.
	if err := s.record(ctx, j.FacilityID, "", "satusehat.send", map[string]any{"appointment_id": j.AppointmentID, "patient_id": v.PatientID, "diagnoses": len(v.Diagnoses)}); err != nil {
		slog.Error("satusehat: audit failed", "job_id", j.ID, "error", err)
		return domain.CodeUnavailable, true
	}
	enc, err := s.gw.Submit(ctx, cr, Bundle(Refs{OrgID: cr.OrganizationID, PatientIHS: ihs, PractitionerIHS: doctor, LocationID: loc.ID, LocationName: loc.Name}, v))
	if err != nil {
		return gatewayCode(j, err)
	}
	if err := s.store.MarkSent(ctx, j.ID, enc); err != nil {
		slog.Error("satusehat: mark sent failed", "job_id", j.ID, "error", err)
	}
	return "", false
}

func gatewayCode(j domain.Job, err error) (string, bool) {
	var ge *domain.GatewayError
	if errors.As(err, &ge) {
		return ge.Code, ge.Retryable
	}
	slog.Error("satusehat: gateway call failed", "job_id", j.ID, "error", err)
	return domain.CodeUnavailable, true
}
