// Command api is the Medikmu HTTP API server.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/sangmul/medikmu-backend/api"
	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	accountingstore "github.com/sangmul/medikmu-backend/internal/accounting/store"
	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	auditloghttp "github.com/sangmul/medikmu-backend/internal/auditlog/http"
	auditlogservice "github.com/sangmul/medikmu-backend/internal/auditlog/service"
	auditlogstore "github.com/sangmul/medikmu-backend/internal/auditlog/store"
	authdomain "github.com/sangmul/medikmu-backend/internal/auth/domain"
	authhttp "github.com/sangmul/medikmu-backend/internal/auth/http"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	billinghttp "github.com/sangmul/medikmu-backend/internal/billing/http"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	chathttp "github.com/sangmul/medikmu-backend/internal/chat/http"
	chatservice "github.com/sangmul/medikmu-backend/internal/chat/service"
	chatstore "github.com/sangmul/medikmu-backend/internal/chat/store"
	compliancehttp "github.com/sangmul/medikmu-backend/internal/compliance/http"
	complianceservice "github.com/sangmul/medikmu-backend/internal/compliance/service"
	compliancestore "github.com/sangmul/medikmu-backend/internal/compliance/store"
	consenthttp "github.com/sangmul/medikmu-backend/internal/consent/http"
	consentservice "github.com/sangmul/medikmu-backend/internal/consent/service"
	consentstore "github.com/sangmul/medikmu-backend/internal/consent/store"
	dashboardhttp "github.com/sangmul/medikmu-backend/internal/dashboard/http"
	dashboardservice "github.com/sangmul/medikmu-backend/internal/dashboard/service"
	dashboardstore "github.com/sangmul/medikmu-backend/internal/dashboard/store"
	directoryhttp "github.com/sangmul/medikmu-backend/internal/directory/http"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	directorystore "github.com/sangmul/medikmu-backend/internal/directory/store"
	doctorshttp "github.com/sangmul/medikmu-backend/internal/doctors/http"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	documentshttp "github.com/sangmul/medikmu-backend/internal/documents/http"
	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	documentsstore "github.com/sangmul/medikmu-backend/internal/documents/store"
	emergencyhttp "github.com/sangmul/medikmu-backend/internal/emergency/http"
	emergencyservice "github.com/sangmul/medikmu-backend/internal/emergency/service"
	emergencystore "github.com/sangmul/medikmu-backend/internal/emergency/store"
	facilitiesdomain "github.com/sangmul/medikmu-backend/internal/facilities/domain"
	facilitieshttp "github.com/sangmul/medikmu-backend/internal/facilities/http"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyhttp "github.com/sangmul/medikmu-backend/internal/family/http"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	fileshttp "github.com/sangmul/medikmu-backend/internal/files/http"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	filesstore "github.com/sangmul/medikmu-backend/internal/files/store"
	growthhttp "github.com/sangmul/medikmu-backend/internal/growth/http"
	immunizationhttp "github.com/sangmul/medikmu-backend/internal/immunization/http"
	inpatienthttp "github.com/sangmul/medikmu-backend/internal/inpatient/http"
	inpatientservice "github.com/sangmul/medikmu-backend/internal/inpatient/service"
	inpatientstore "github.com/sangmul/medikmu-backend/internal/inpatient/store"
	kiabookhttp "github.com/sangmul/medikmu-backend/internal/kiabook/http"
	labshttp "github.com/sangmul/medikmu-backend/internal/labs/http"
	linkshttp "github.com/sangmul/medikmu-backend/internal/links/http"
	maternalhttp "github.com/sangmul/medikmu-backend/internal/maternal/http"
	medicineshttp "github.com/sangmul/medikmu-backend/internal/medicines/http"
	medicinesservice "github.com/sangmul/medikmu-backend/internal/medicines/service"
	medicinesstore "github.com/sangmul/medikmu-backend/internal/medicines/store"
	mytaxservice "github.com/sangmul/medikmu-backend/internal/mytax/service"
	mytaxstore "github.com/sangmul/medikmu-backend/internal/mytax/store"
	notificationsdomain "github.com/sangmul/medikmu-backend/internal/notifications/domain"
	notificationshttp "github.com/sangmul/medikmu-backend/internal/notifications/http"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	notificationsstore "github.com/sangmul/medikmu-backend/internal/notifications/store"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	patientviewhttp "github.com/sangmul/medikmu-backend/internal/patientview/http"
	pharmacyhttp "github.com/sangmul/medikmu-backend/internal/pharmacy/http"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	pharmacystore "github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/bpjs"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
	"github.com/sangmul/medikmu-backend/internal/platform/objstore"
	"github.com/sangmul/medikmu-backend/internal/platform/push"
	"github.com/sangmul/medikmu-backend/internal/platform/sms"
	rxhttp "github.com/sangmul/medikmu-backend/internal/prescriptions/http"
	printinghttp "github.com/sangmul/medikmu-backend/internal/printing/http"
	printingservice "github.com/sangmul/medikmu-backend/internal/printing/service"
	privacyhttp "github.com/sangmul/medikmu-backend/internal/privacy/http"
	qualityhttp "github.com/sangmul/medikmu-backend/internal/quality/http"
	qualityservice "github.com/sangmul/medikmu-backend/internal/quality/service"
	qualitystore "github.com/sangmul/medikmu-backend/internal/quality/store"
	radiologyhttp "github.com/sangmul/medikmu-backend/internal/radiology/http"
	radiologyservice "github.com/sangmul/medikmu-backend/internal/radiology/service"
	radiologystore "github.com/sangmul/medikmu-backend/internal/radiology/store"
	realtimehttp "github.com/sangmul/medikmu-backend/internal/realtime/http"
	realtimeservice "github.com/sangmul/medikmu-backend/internal/realtime/service"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
	reportinghttp "github.com/sangmul/medikmu-backend/internal/reporting/http"
	reportingservice "github.com/sangmul/medikmu-backend/internal/reporting/service"
	reportingstore "github.com/sangmul/medikmu-backend/internal/reporting/store"
	rosterhttp "github.com/sangmul/medikmu-backend/internal/roster/http"
	rosterservice "github.com/sangmul/medikmu-backend/internal/roster/service"
	rosterstore "github.com/sangmul/medikmu-backend/internal/roster/store"
	satusehatgateway "github.com/sangmul/medikmu-backend/internal/satusehat/gateway"
	satusehathttp "github.com/sangmul/medikmu-backend/internal/satusehat/http"
	satusehatservice "github.com/sangmul/medikmu-backend/internal/satusehat/service"
	satusehatstore "github.com/sangmul/medikmu-backend/internal/satusehat/store"
	schedulehttp "github.com/sangmul/medikmu-backend/internal/schedule/http"
	scheduleservice "github.com/sangmul/medikmu-backend/internal/schedule/service"
	settingsdomain "github.com/sangmul/medikmu-backend/internal/settings/domain"
	settingshttp "github.com/sangmul/medikmu-backend/internal/settings/http"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
	settingsstore "github.com/sangmul/medikmu-backend/internal/settings/store"
	subscriptiondomain "github.com/sangmul/medikmu-backend/internal/subscription/domain"
	subscriptiongateway "github.com/sangmul/medikmu-backend/internal/subscription/gateway"
	subscriptionhttp "github.com/sangmul/medikmu-backend/internal/subscription/http"
	subscriptionservice "github.com/sangmul/medikmu-backend/internal/subscription/service"
	subscriptionstore "github.com/sangmul/medikmu-backend/internal/subscription/store"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	var mail mailer.Mailer = mailer.Log{LogBody: cfg.Env == "development"}
	if cfg.MailDriver == "smtp" {
		mail = mailer.SMTP{Host: cfg.SMTPHost, Port: cfg.SMTPPort, User: cfg.SMTPUser, Pass: cfg.SMTPPass, From: cfg.MailFrom}
	}

	auditor := audit.NewPostgres(pool)
	objects, localObjects, err := newObjectStore(cfg)
	if err != nil {
		return err
	}

	// Credential endpoints: 20 requests/minute per client IP on average, bursts of 10.
	authLimiter := httpx.NewLimiter(20, 10)
	// Endpoints that send e-mail: 5 per hour per client IP (the per-e-mail limit is in the service).
	codeLimiter := httpx.NewHourlyLimiter(5)

	filesSvc := filesservice.New(filesstore.New(pool), objects, auditor, filesservice.WithTTLs(cfg.FilesUploadTTL, cfg.FilesURLTTL))
	go sweepFiles(ctx, filesSvc)
	// BPJS status cache (#38). There is no BPJS client yet (credentials are a partnership with BPJS), so the status stays unknown.
	familyStore := familystore.New(pool)
	var bpjsClient familydomain.BPJSClient // nil without credentials: the card status stays unknown
	if bc := (bpjs.Config{BaseURL: cfg.BPJSVClaimURL, ConsID: cfg.BPJSConsID, SecretKey: cfg.BPJSSecretKey, UserKey: cfg.BPJSUserKey}); bc.Valid() {
		vc, err := bpjs.New(bc)
		if err != nil {
			return fmt.Errorf("bpjs client: %w", err)
		}
		bpjsClient = bpjsChecker{vc}
		slog.Info("bpjs card status check enabled")
	}
	familySvc := familyservice.New(familyStore, familyservice.WithBPJS(bpjsClient, familyStore))
	pusher, err := newPushSender(cfg)
	if err != nil {
		return err
	}
	// Realtime gateway (#37): one in-process hub; chat, bookings and notifications publish to it through small ports.
	hub := realtimeservice.NewHub()
	defer hub.Shutdown()
	notifSvc := notificationsservice.New(notificationsstore.New(pool), notificationsservice.WithPush(pusher), notificationsservice.WithMailer(mail),
		notificationsservice.WithEvents(notificationEvents{hub}), notificationsservice.WithFamily(familyMembers{familySvc}), notificationsservice.WithResolver(familyMembers{familySvc}))
	go notifSvc.Run(ctx, 2)
	totpKey, err := totpEncKey(cfg)
	if err != nil {
		return err
	}
	authSvc, err := authservice.New(authstore.New(pool), authservice.Config{
		JWTSecret:  []byte(cfg.JWTSecret),
		Issuer:     cfg.JWTIssuer,
		AccessTTL:  cfg.AccessTTL,
		RefreshTTL: cfg.RefreshTTL,
		Mailer:     mail,
		Audit:      auditor,
		TOTPKey:    totpKey,
		Notifier:   securityNotices{notifSvc},
		SMS:        smsSender(cfg),
		Avatars:    avatarFiles{filesSvc},
	})
	if err != nil {
		return err
	}

	go purgeSecurity(ctx, authSvc)
	go purgeNotifications(ctx, notifSvc)
	facilitiesSvc := facilitiesservice.New(facilitiesstore.New(pool), auditor, facilitiesservice.WithMailer(mail, cfg.WebBaseURL), facilitiesservice.WithFiles(facilityFiles{filesSvc}))
	settingsSvc := settingsservice.New(settingsstore.New(pool), auditor,
		settingsservice.WithFiles(settingsFiles{filesSvc}), settingsservice.WithDirectory(userDirectory{authSvc}),
		settingsservice.WithNotifier(licenceNotices{facilities: facilitiesSvc, notifications: notifSvc}))
	// Schedule (hours, leave, slots) and appointments depend on each other through adapters (scheduling.go).
	// Schedule (hours, leave, slots), appointments, patients and records depend on each other through adapters
	// (scheduling.go, records.go); the stack connects them.
	stack := newClinicalStack(pool, auditor, filesSvc)
	sched, patientsSvc, recordsSvc, labsSvc := stack.scheduling, stack.patients, stack.records, stack.labs
	stack.rxSigner.auth = authSvc               // the signing PIN and signing tokens of the doctor
	stack.rxSettings.facilities = facilitiesSvc // pharmacist_required of the pharmacy
	stack.bookingEvents.hub = hub
	stack.rxNotices.svc = notifSvc // a prescription the pharmacy returned tells its doctor
	scheduleSvc, appointmentsSvc := sched.schedule, sched.appointments
	notifSvc.AddHomeSource(homeSource{bookings: appointmentsSvc, prescriptions: stack.view}) // the patient app's home: next visit, prescriptions to collect
	idemStore := idempotency.NewPostgres(pool)
	go purgeIdempotency(ctx, idemStore)
	go expireAppointmentRequests(ctx, appointmentsSvc)
	mounts := []httpx.Mount{
		httpx.Readyz(pool.Ping),
		familyhttp.New(familySvc, authSvc.VerifyAccessToken, familyhttp.WithBPJSLimiter(httpx.NewHourlyLimiter(3))).Mount,
		// Patient-facing medicine catalog (#38): reference data, 60 reads a minute per user.
		medicineshttp.New(medicinesservice.New(medicinesstore.New(pool)), authSvc.VerifyAccessToken, medicineshttp.WithLimiter(httpx.NewLimiter(60, 30))).Mount,
		facilitieshttp.New(facilitiesSvc, authSvc.VerifyAccessToken,
			facilitieshttp.WithPreviewRateLimit(httpx.NewLimiter(20, 10).Middleware(cfg.TrustProxy))).Mount,
		authhttp.New(authSvc,
			authhttp.WithRateLimit(authLimiter.Middleware(cfg.TrustProxy)),
			authhttp.WithCodeRateLimit(codeLimiter.Middleware(cfg.TrustProxy)),
			authhttp.WithTrustProxy(cfg.TrustProxy),
			authhttp.WithSecurity(authSvc),
		).Mount,
		patientshttp.New(patientsSvc, authSvc.VerifyAccessToken).Mount,
		linkshttp.New(stack.links, authSvc.VerifyAccessToken).Mount,
		// Privacy (#29): the patient's access log, grants and codes; redeeming a code is 10 a minute per staff user.
		kiabookhttp.New(stack.kia, authSvc.VerifyAccessToken, kiabookhttp.WithTapLimiter(httpx.NewLimiter(60, 1)), kiabookhttp.WithBookLimiter(httpx.NewLimiter(6, 3))).Mount,
		maternalhttp.New(stack.maternal, authSvc.VerifyAccessToken).Mount,
		immunizationhttp.New(stack.immunization, authSvc.VerifyAccessToken).Mount,
		growthhttp.New(stack.growth, authSvc.VerifyAccessToken).Mount,
		patientviewhttp.New(stack.view, authSvc.VerifyAccessToken, patientviewhttp.WithDoseLimiter(httpx.NewLimiter(60, 30))).Mount,
		privacyhttp.New(stack.privacy, authSvc.VerifyAccessToken, privacyhttp.WithLimiters(httpx.NewLimiter(10, 10), httpx.NewLimiter(10, 5))).Mount,
	}
	// Doctors: bookable requires at least one hours row, answered by the schedule service.
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), auditor, doctorsservice.WithHours(doctorHours{scheduleSvc}))
	mounts = append(mounts, doctorshttp.New(doctorsSvc, authSvc.VerifyAccessToken).Mount)
	mounts = append(mounts, schedulehttp.New(scheduleSvc, authSvc.VerifyAccessToken).Mount)
	// Public doctor directory of the patient app (#26): listed doctors, reviews and open slots, 60 reads a minute per user.
	directorySvc := directoryservice.New(directorystore.New(pool), directorySlots{scheduleSvc})
	mounts = append(mounts, directoryhttp.New(directorySvc, authSvc.VerifyAccessToken, directoryhttp.WithLimiter(httpx.NewLimiter(60, 30))).Mount)
	// The patient app's bookings (#27) use the directory (doctor ids, fees, slot grid) and the family module.
	sched.bookingDir.dir = directorySvc
	sched.bookingFamily.svc = familySvc
	// Billing (#39): one bill per visit; payments are idempotent.
	billingStore := billingstore.New(pool)
	billingSvc := billingservice.New(billingStore, billingVisits{appointmentsSvc}, billingPatients{patientsSvc}, billingFees{doctorsSvc}, auditor,
		billingservice.WithDiagnoses(billingDiagnoses{recordsSvc}), billingservice.WithFacility(billingFacility{facilitiesSvc}), billingservice.WithTariffs(billingStore))
	stack.view.SetInvoices(viewInvoices{billingSvc}) // the patient app reads its bills (#38)
	tariffSvc := billingservice.NewTariffs(billingStore, billingDoctors{doctorsSvc}, billingLabs{labsSvc}, auditor)
	mounts = append(mounts, billinghttp.New(billingSvc, authSvc.VerifyAccessToken, billinghttp.WithIdempotency(idemStore), billinghttp.WithTariffs(tariffSvc)).Mount)
	// Licence billing (#41): Medikmu's own invoices, paid through a gateway.
	var payGateway subscriptiondomain.Gateway
	if cfg.PaymentGateway == "fake" {
		payGateway = subscriptiongateway.NewFake(cfg.PaymentWebhookSecret)
	}
	subscriptionSvc := subscriptionservice.New(subscriptionstore.New(pool), subscriptionFacilities{facilitiesSvc}, payGateway, auditor)
	mounts = append(mounts, subscriptionhttp.New(subscriptionSvc, authSvc.VerifyAccessToken, subscriptionhttp.WithIdempotency(idemStore)).Mount)
	// Documents (#42): drafts by the team, issued by a doctor with the signing PIN.
	documentsSvc := documentsservice.New(documentsstore.New(pool), docPatients{patientsSvc}, &docSigner{auth: authSvc, settings: settingsSvc}, auditor,
		documentsservice.WithVisits(docVisits{appointmentsSvc}), documentsservice.WithFees(docFees{tariffs: tariffSvc, billing: billingSvc}),
		documentsservice.WithAppointments(docAppointments{appointmentsSvc}), documentsservice.WithIdentity(&printIdentity{facilities: facilitiesSvc, settings: settingsSvc}),
		documentsservice.WithVerifyURL(cfg.WebBaseURL))
	mounts = append(mounts, documentshttp.New(documentsSvc, authSvc.VerifyAccessToken).Mount)
	rosterSvc := rosterservice.New(rosterstore.New(pool), rosterStaff{facilitiesSvc}, auditor)
	mounts = append(mounts, rosterhttp.New(rosterSvc, authSvc.VerifyAccessToken).Mount)
	pharmacySvc := pharmacyservice.New(pharmacystore.New(pool), auditor, pharmacyservice.WithDesk(&pharmacyDesk{rx: stack.rx}),
		pharmacyservice.WithVisitBilling(pharmacyBilling{billingSvc}), pharmacyservice.WithIdentity(pharmacyIdentity{facilitiesSvc}))
	stack.rxPlanner.svc = pharmacySvc // the prescriptions module plans pharmacy stock through it (#60)
	mounts = append(mounts, pharmacyhttp.New(pharmacySvc, authSvc.VerifyAccessToken, pharmacyhttp.WithIdempotency(idemStore)).Mount)
	// Emergency room (#70, #71): arrivals, triage queue, readings, observation beds; medicine from the clinic stock and ER charges on the bill.
	emergencyStore := emergencystore.New(pool)
	emergencySvc := emergencyservice.New(emergencyStore, emergencyPatients{patientsSvc}, emergencyStaff{facilitiesSvc}, auditor,
		emergencyservice.WithMedication(emergencyStore, emergencyPharmacy{pharmacySvc}, emergencyBilling{svc: billingSvc, patients: patientsSvc}))
	mounts = append(mounts, emergencyhttp.New(emergencySvc, authSvc.VerifyAccessToken, idemStore).Mount)
	// Inpatient (#64): wards, beds and the bed board. The ward is served by the clinic pharmacy's stock (#66), so pharmacy is built first.
	inpatientStore := inpatientstore.New(pool)
	inpatientSvc := inpatientservice.New(inpatientStore, inpatientFacilities{facilitiesSvc}, auditor, inpatientservice.WithOccupants(inpatientStore),
		inpatientservice.WithAdmissions(inpatientStore, inpatientStaff{facilitiesSvc}, inpatientPatients{patientsSvc}),
		inpatientservice.WithBilling(inpatientBilling{billingSvc}),
		inpatientservice.WithMedication(inpatientStore, inpatientPharmacy{pharmacySvc}, inpatientDoseBilling{billingSvc}), inpatientservice.WithDuty(inpatientDuty{rosterSvc}))
	mounts = append(mounts, inpatienthttp.New(inpatientSvc, authSvc.VerifyAccessToken, inpatienthttp.WithAdmissions(inpatientSvc, idemStore), inpatienthttp.WithDischarge(inpatientSvc), inpatienthttp.WithSurgery(inpatientSvc), inpatienthttp.WithMedication(inpatientSvc), inpatienthttp.WithReferrals(inpatientSvc)).Mount)
	// Radiology (#68): orders from the ward, billed to the stay when the image is taken.
	radiologySvc := radiologyservice.New(radiologystore.New(pool), radiologyStays{inpatientSvc}, radiologyStaff{facilitiesSvc}, auditor,
		radiologyservice.WithPatients(radiologyPatients{patientsSvc}))
	mounts = append(mounts, radiologyhttp.New(radiologySvc, authSvc.VerifyAccessToken, idemStore).Mount)
	// Accounting (#45): the books, derived from paid bills; finance reads, the manager writes.
	taxKey, err := taxEncKey(cfg)
	if err != nil {
		return err
	}
	accountingSvc := accountingservice.New(accountingstore.New(pool), accountingBills{billingSvc}, auditor, accountingservice.WithTaxIDKey(taxKey), accountingservice.WithInventory(accountingInventory{pharmacySvc}))
	mounts = append(mounts, accountingMount(accountingSvc, authSvc.VerifyAccessToken))
	// Quality (#52): incident reports, hand hygiene rounds and the medical waste log. The compliance summary counts from it.
	qualitySvc := qualityservice.New(qualitystore.New(pool), qualityPatients{patientsSvc}, auditor)
	mounts = append(mounts, qualityhttp.New(qualitySvc, authSvc.VerifyAccessToken).Mount)
	// MyTax (#49): the practitioner's own tax-return worksheet, personal and sealed; the clinic's fees come from accounting.
	mytaxSvc := mytaxservice.New(mytaxstore.New(pool), mytaxDirectory{auth: authSvc, accounting: accountingSvc}, mytaxBooks{accountingSvc}, auditor, mytaxservice.WithKey(taxKey))
	mounts = append(mounts, mytaxMount(mytaxSvc, authSvc.VerifyAccessToken))
	// Compliance (#50): the clinic's standards profile, papers and the team's practice permits.
	complianceSvc := complianceservice.New(compliancestore.New(pool), complianceFacilities{facilitiesSvc}, complianceTeam{facilitiesSvc}, complianceCredentials{settingsSvc}, auditor,
		complianceservice.WithFiles(complianceFiles{filesSvc}), complianceservice.WithIncidents(qualitySvc))
	mounts = append(mounts, compliancehttp.New(complianceSvc, authSvc.VerifyAccessToken).Mount)
	// Consent (#51): immutable patient consents; other modules ask consentSvc.HasActive.
	consentSvc := consentservice.New(consentstore.New(pool), consentPatients{patientsSvc}, auditor)
	mounts = append(mounts, consenthttp.New(consentSvc, authSvc.VerifyAccessToken).Mount)
	// Compliance reports (#53): NIK readiness, the SATUSEHAT FHIR bundle, the monthly visit report and the standards evidence. Read-only.
	reportingSvc := reportingservice.New(reportingstore.New(pool), auditor)
	mounts = append(mounts, reportinghttp.New(reportingSvc, authSvc.VerifyAccessToken).Mount)
	// SATUSEHAT connector: per-facility OAuth2 credentials (sealed) and an outbox that sends finished visits to the national platform.
	satusehatKey, err := satusehatEncKey(cfg)
	if err != nil {
		return err
	}
	satusehatSvc := satusehatservice.New(satusehatstore.New(pool), satusehatgateway.New(satusehatgateway.Config{AuthURL: cfg.SatuSehatAuthURL, FHIRURL: cfg.SatuSehatFHIRURL, KYCURL: cfg.SatuSehatKYCURL}), auditor,
		satusehatservice.WithKey(satusehatKey))
	mounts = append(mounts, satusehathttp.New(satusehatSvc, authSvc.VerifyAccessToken).Mount)
	go satusehatSvc.Run(ctx)
	// Dashboard (#44): per-role numbers, read-only, cached for 30 seconds; revenue comes from billing.
	dashboardSvc := dashboardservice.New(dashboardstore.New(pool), auditor, dashboardservice.WithRevenue(billingStore), dashboardservice.WithInpatient(dashboardInpatient{inpatientSvc}))
	mounts = append(mounts, dashboardhttp.New(dashboardSvc, authSvc.VerifyAccessToken).Mount)
	// Chat (#36): parent and doctor, about one family member. Opening one needs a booking with the doctor; 30 messages a minute per user.
	chatSvc := chatservice.New(chatstore.New(pool), chatDoctors{directorySvc}, chatMembers{familySvc}, chatBookings{appointmentsSvc, directorySvc}, auditor,
		chatservice.WithFiles(chatFiles{filesSvc}), chatservice.WithLabs(chatLabs{labsSvc, stack.links}), chatservice.WithNotifier(chatNotices{notifSvc}), chatservice.WithEvents(chatEvents{hub}),
		chatservice.WithStaffStart(chatStaffDoctors{directorySvc}, stack.links, appointmentsSvc))
	filesSvc.RegisterAuthorizer(chatMessageAttachedType, func(ctx context.Context, who authctx.Principal, f filesdomain.File) (bool, error) {
		return chatSvc.CanReadFile(ctx, who, f.AttachedToID)
	})
	mounts = append(mounts, realtimehttp.New(hub, realtimeservice.NewTickets(nil, 0), realtimeChat{chatSvc}, authSvc.VerifyAccessToken,
		realtimehttp.WithOrigins(cfg.CORSAllowedOrigins), realtimehttp.WithPublicBaseURL(cfg.PublicBaseURL), realtimehttp.WithTicketLimiter(httpx.NewLimiter(60, 30)), realtimehttp.WithTicketIPLimiter(httpx.NewLimiter(300, 120), cfg.TrustProxy)).Mount)
	mounts = append(mounts, chathttp.New(chatSvc, authSvc.VerifyAccessToken, chathttp.WithSendLimiter(httpx.NewLimiter(30, 10))).Mount)
	mounts = append(mounts, appointmentshttp.NewBookings(appointmentsSvc, authSvc.VerifyAccessToken, appointmentshttp.WithBookingIdempotency(idemStore)).Mount)
	mounts = append(mounts, appointmentshttp.New(appointmentsSvc, authSvc.VerifyAccessToken, appointmentshttp.WithIdempotency(idemStore)).Mount)
	// Visits, queue board and call settings are the same service; the vitals badge comes from the records module
	// and the lab counts from the labs module, both through WithVisitExtras (visitExtras adapter).
	mounts = append(mounts, appointmentshttp.NewVisits(appointmentsSvc, authSvc.VerifyAccessToken).Mount)
	// Requests to confirm (#15). The patient app creates them with appointmentsSvc.CreateRequest (#27); the parent
	// push on approve, decline and expiry plugs in with appointmentsservice.WithRequestNotifier once it is built.
	mounts = append(mounts, appointmentshttp.NewRequests(appointmentsSvc, authSvc.VerifyAccessToken).Mount)
	// Records (#16): visit vitals, diagnoses and the ICD-10 catalog. Notes, sketches and ECG extend the same module.
	mounts = append(mounts, recordshttp.New(recordsSvc, authSvc.VerifyAccessToken).Mount)
	// Labs (#20): catalog, outside-lab suggestions and orders. Results and review extend the same module.
	mounts = append(mounts, labshttp.New(labsSvc, authSvc.VerifyAccessToken, labshttp.WithIdempotency(idemStore)).Mount)
	// Prescriptions (#22): drafts, signing and current medicines. The safety engine and formulary (#23) are wired in
	// records.go; the pharmacy hand-off (#24) is wired there too (directory, queue, settings, notices).
	mounts = append(mounts, rxhttp.New(stack.rx, authSvc.VerifyAccessToken, rxhttp.WithIdempotency(idemStore)).Mount)
	mounts = append(mounts, settingshttp.New(settingsSvc, authSvc.VerifyAccessToken).Mount)
	// Printable PDFs (#25): prescription, lab report, requisition, patient summary and ECG.
	printSvc := printingservice.New(printSource{rx: stack.rx, labs: labsSvc, records: recordsSvc, patients: patientsSvc}, auditor,
		printingservice.WithIdentity(&printIdentity{facilities: facilitiesSvc, settings: settingsSvc}))
	mounts = append(mounts, printinghttp.New(printSvc, authSvc.VerifyAccessToken).Mount)
	mounts = append(mounts, notificationshttp.New(notifSvc, authSvc.VerifyAccessToken).Mount)
	mounts = append(mounts, auditloghttp.New(auditlogservice.New(auditlogstore.New(pool), auditor), authSvc.VerifyAccessToken,
		auditloghttp.WithEventLimiter(httpx.NewLimiter(60, 30))).Mount)
	mounts = append(mounts, fileshttp.New(filesSvc, authSvc.VerifyAccessToken).Mount)
	if localObjects != nil {
		mounts = append(mounts, localObjects.Mount) // signed PUT/GET URLs of the development store
	}
	if cfg.Env != "production" {
		mounts = append(mounts, api.Mount) // /docs and /openapi.yaml
	}

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpx.NewRouter(cfg, mounts...),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", cfg.HTTPAddr, "env", cfg.Env)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// newObjectStore builds the configured storage. The second result is non-nil only for the local driver, which
// the API itself must serve.
func newObjectStore(cfg config.Config) (objstore.Store, *objstore.Local, error) {
	if cfg.StorageDriver == "s3" {
		s, err := objstore.NewS3(objstore.S3Config{
			Endpoint: cfg.S3Endpoint, PublicEndpoint: cfg.S3PublicURL, Bucket: cfg.S3Bucket, Region: cfg.S3Region,
			AccessKey: cfg.S3AccessKey, SecretKey: cfg.S3SecretKey, VirtualHosted: cfg.S3VirtualHost,
		})
		return s, nil, err
	}
	// The local store's URL signing key is derived from the JWT secret, so no extra secret is needed in development.
	sum := sha256.Sum256([]byte("medikmu/files/local/v1:" + cfg.JWTSecret))
	l, err := objstore.NewLocal(cfg.FilesLocalDir, cfg.PublicBaseURL, sum[:])
	return l, l, err
}

// sweepFiles removes abandoned uploads once an hour until ctx ends.
func sweepFiles(ctx context.Context, svc *filesservice.Service) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.Sweep(ctx); err != nil {
				slog.Error("file sweep failed", "error", err)
			} else if n > 0 {
				slog.Info("file sweep removed abandoned uploads", "count", n)
			}
		}
	}
}

// doctorHours adapts the schedule service to the port the doctors module declares (doctorsservice.HoursChecker),
// so neither module imports the other.
type doctorHours struct{ svc *scheduleservice.Service }

func (d doctorHours) HasHours(ctx context.Context, facilityID, userID string) (bool, error) {
	return d.svc.HasHours(ctx, facilityID, userID)
}

// facilityFiles adapts the files service to the port the facilities module declares, so neither imports the other.
type facilityFiles struct{ svc *filesservice.Service }

func (f facilityFiles) CheckAttachable(ctx context.Context, owner, facilityID, purpose string, ids []string) error {
	return mapFileErr(f.svc.CheckAttachable(ctx, owner, facilityID, purpose, ids))
}

func (f facilityFiles) AttachToFacility(ctx context.Context, owner, facilityID, purpose string, ids []string) error {
	return mapFileErr(f.svc.AttachToFacility(ctx, owner, facilityID, purpose, ids))
}

func (f facilityFiles) DownloadURL(ctx context.Context, who authctx.Principal, fileID string) (string, error) {
	return f.svc.DownloadURL(ctx, who, fileID)
}

func mapFileErr(err error) error {
	if errors.Is(err, filesdomain.ErrNotFound) {
		return facilitiesdomain.ErrFileNotFound
	}
	return err
}

// smsSender returns the SMS provider. None is chosen yet: development prints codes to the console, every other
// environment has no sender, so phone OTP answers 503 sms_unavailable instead of pretending to send.
func smsSender(cfg config.Config) sms.Sender {
	if cfg.Env == "development" {
		return sms.Log{LogBody: true}
	}
	return nil
}

// avatarFiles adapts the files service to the auth module's AvatarFiles port.
type avatarFiles struct{ svc *filesservice.Service }

func (a avatarFiles) Attach(ctx context.Context, userID, fileID string) error {
	who := authctx.Principal{UserID: userID}
	d, err := a.svc.Get(ctx, who, fileID, "inline")
	if err != nil {
		if errors.Is(err, filesdomain.ErrNotFound) || errors.Is(err, filesdomain.ErrNotReady) {
			return authdomain.ErrFileNotFound
		}
		return err
	}
	if d.File.OwnerUserID != userID || d.File.Purpose != filesdomain.PurposeAvatar {
		return authdomain.ErrFileNotFound
	}
	if d.File.AttachedToType == "avatar" && d.File.AttachedToID == userID {
		return nil // the same picture again
	}
	if err := a.svc.Attach(ctx, userID, fileID, "avatar", userID); err != nil {
		if errors.Is(err, filesdomain.ErrNotFound) || errors.Is(err, filesdomain.ErrAlreadyAttached) || errors.Is(err, filesdomain.ErrNotAttachableNow) {
			return authdomain.ErrFileNotFound
		}
		return err
	}
	return nil
}

func (a avatarFiles) URL(ctx context.Context, userID, fileID string) (string, error) {
	return a.svc.DownloadURL(ctx, authctx.Principal{UserID: userID}, fileID)
}

// settingsFiles adapts the files service to the port the settings module declares (the practitioner photo).
type settingsFiles struct{ svc *filesservice.Service }

func (f settingsFiles) CheckAttachable(ctx context.Context, owner, facilityID, purpose string, ids []string) error {
	return mapSettingsFileErr(f.svc.CheckAttachable(ctx, owner, facilityID, purpose, ids))
}

func (f settingsFiles) AttachToFacility(ctx context.Context, owner, facilityID, purpose string, ids []string) error {
	return mapSettingsFileErr(f.svc.AttachToFacility(ctx, owner, facilityID, purpose, ids))
}

func (f settingsFiles) DownloadURL(ctx context.Context, who authctx.Principal, fileID string) (string, error) {
	return f.svc.DownloadURL(ctx, who, fileID)
}

func mapSettingsFileErr(err error) error {
	if errors.Is(err, filesdomain.ErrNotFound) {
		return settingsdomain.ErrFileNotFound
	}
	return err
}

// userDirectory adapts the auth service to the settings module's Directory port.
type userDirectory struct{ svc *authservice.Service }

func (d userDirectory) FullName(ctx context.Context, userID string) (string, error) {
	me, err := d.svc.Me(ctx, userID)
	if err != nil {
		return "", err
	}
	return me.User.FullName, nil
}

// licenceNotices tells a facility's admins that a practitioner changed a licence number.
type licenceNotices struct {
	facilities    *facilitiesservice.Service
	notifications *notificationsservice.Service
}

func (n licenceNotices) LicenceChanged(ctx context.Context, facilityID, practitionerID string) error {
	admins, err := n.facilities.AdminIDs(ctx, facilityID)
	if err != nil {
		return err
	}
	var firstErr error
	for _, id := range admins {
		if id == practitionerID {
			continue // an admin who edits their own licence does not need telling
		}
		err := n.notifications.Notify(ctx, notificationsdomain.Event{UserID: id, FacilityID: facilityID, Kind: notificationsdomain.KindSystem,
			Data: map[string]any{"reason": "licence_changed", "practitioner_id": practitionerID}, DedupeKey: "licence:" + practitionerID})
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// newPushSender returns the FCM sender, or a no-op when no credentials are configured.
func newPushSender(cfg config.Config) (push.Sender, error) {
	raw := strings.TrimSpace(cfg.FCMCredentials)
	if raw == "" {
		slog.Info("push notifications disabled: FCM_CREDENTIALS_JSON is not set")
		return push.Noop{}, nil
	}
	if !strings.HasPrefix(raw, "{") {
		b, err := os.ReadFile(raw) // #nosec G304 -- operator-supplied path from the environment
		if err != nil {
			return nil, fmt.Errorf("read FCM credentials file: %w", err)
		}
		raw = string(b)
	}
	return push.NewFCM([]byte(raw), nil)
}

// purgeNotifications removes notifications past the retention period once an hour until ctx ends.
func purgeNotifications(ctx context.Context, svc *notificationsservice.Service) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.Purge(ctx); err != nil {
				slog.Error("notification purge failed", "error", err)
			} else if n > 0 {
				slog.Info("notification purge removed expired notifications", "count", n)
			}
		}
	}
}

// totpEncKey returns the key that encrypts authenticator secrets: TOTP_ENC_KEY, or in development a key derived from
// JWT_SECRET (config.Load rejects an empty key in production).
func totpEncKey(cfg config.Config) ([]byte, error) {
	if cfg.TOTPEncKey == "" {
		return nil, nil // the auth service derives one
	}
	k, err := hex.DecodeString(cfg.TOTPEncKey)
	if err != nil {
		return nil, fmt.Errorf("TOTP_ENC_KEY: %w", err)
	}
	return k, nil
}

// satusehatEncKey returns the key that seals SATUSEHAT client secrets, nil when SATUSEHAT_ENC_KEY is not set.
func satusehatEncKey(cfg config.Config) ([]byte, error) {
	if cfg.SatuSehatEncKey == "" {
		return nil, nil
	}
	k, err := hex.DecodeString(cfg.SatuSehatEncKey)
	if err != nil {
		return nil, fmt.Errorf("SATUSEHAT_ENC_KEY: %w", err)
	}
	return k, nil
}

// taxEncKey returns the key that encrypts doctors' tax IDs, nil when TAX_ENC_KEY is not set.
func taxEncKey(cfg config.Config) ([]byte, error) {
	if cfg.TaxEncKey == "" {
		return nil, nil
	}
	k, err := hex.DecodeString(cfg.TaxEncKey)
	if err != nil {
		return nil, fmt.Errorf("TAX_ENC_KEY: %w", err)
	}
	return k, nil
}

// securityNotices adapts the notifications module to the auth module's Notifier port.
type securityNotices struct{ svc *notificationsservice.Service }

func (n securityNotices) SecurityChanged(ctx context.Context, userID, facilityID, reason string) error {
	return n.svc.Notify(ctx, notificationsdomain.Event{UserID: userID, FacilityID: facilityID, Kind: notificationsdomain.KindSecurityAlert,
		Data: map[string]any{"reason": reason}})
}

// purgeSecurity removes old sign-in events, idle sessions and expired signing tokens once an hour until ctx ends.
func purgeSecurity(ctx context.Context, svc *authservice.Service) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.PurgeSecurity(ctx); err != nil {
				slog.Error("security purge failed", "error", err)
			} else if n > 0 {
				slog.Info("security purge removed old rows", "count", n)
			}
		}
	}
}

// familyMembers adapts the family service to the ports the notifications module declares.
type familyMembers struct{ svc *familyservice.Service }

func (f familyMembers) CheckMember(ctx context.Context, userID, id string) error {
	if _, err := f.svc.Get(ctx, authctx.Principal{UserID: userID}, id); err != nil {
		if errors.Is(err, familydomain.ErrNotFound) {
			return notificationsdomain.ErrFamilyMemberNotFound
		}
		return err
	}
	return nil
}

func (f familyMembers) FamilyMemberName(ctx context.Context, userID, id string) (string, bool) {
	m, err := f.svc.Get(ctx, authctx.Principal{UserID: userID}, id)
	if err != nil {
		return "", false
	}
	return m.FullName, true
}

// PatientName is not wired: reading a patient's name is an audited read, which a notification list must not trigger.
// Staff notification details therefore stay generic until the producers (labs, messages) provide a safe lookup.
func (f familyMembers) PatientName(context.Context, string, string) (string, bool) { return "", false }
