package main

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	growthservice "github.com/sangmul/medikmu-backend/internal/growth/service"
	growthstore "github.com/sangmul/medikmu-backend/internal/growth/store"
	growthwho "github.com/sangmul/medikmu-backend/internal/growth/who"
	immservice "github.com/sangmul/medikmu-backend/internal/immunization/service"
	immstore "github.com/sangmul/medikmu-backend/internal/immunization/store"
	kiaservice "github.com/sangmul/medikmu-backend/internal/kiabook/service"
	kiastore "github.com/sangmul/medikmu-backend/internal/kiabook/store"
	labsservice "github.com/sangmul/medikmu-backend/internal/labs/service"
	labsstore "github.com/sangmul/medikmu-backend/internal/labs/store"
	linksservice "github.com/sangmul/medikmu-backend/internal/links/service"
	linksstore "github.com/sangmul/medikmu-backend/internal/links/store"
	matservice "github.com/sangmul/medikmu-backend/internal/maternal/service"
	matstore "github.com/sangmul/medikmu-backend/internal/maternal/store"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	patientsstore "github.com/sangmul/medikmu-backend/internal/patients/store"
	patientviewservice "github.com/sangmul/medikmu-backend/internal/patientview/service"
	patientviewstore "github.com/sangmul/medikmu-backend/internal/patientview/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	rxservice "github.com/sangmul/medikmu-backend/internal/prescriptions/service"
	rxstore "github.com/sangmul/medikmu-backend/internal/prescriptions/store"
	privacyservice "github.com/sangmul/medikmu-backend/internal/privacy/service"
	privacystore "github.com/sangmul/medikmu-backend/internal/privacy/store"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
	recordsstore "github.com/sangmul/medikmu-backend/internal/records/store"
)

// The records module reads visits from appointments and patients from patients, and the appointments queue shows a
// vitals badge read from records. Neither module imports the other: these adapters implement each side's port.

// clinicalStack is the set of modules that call each other: schedule, appointments, patients and records.
type clinicalStack struct {
	scheduling
	patients *patientsservice.Service
	records  *recordsservice.Service
	labs     *labsservice.Service
	// rx is the prescriptions service. rxSigner connects it to the auth module's signing PIN: main sets its auth field
	// (a stack built without it answers 503 signing_unavailable on sign).
	rx *rxservice.Service
	// links is the links module (#28): the access rule of every patient-facing health endpoint and the front desk's link.
	links *linksservice.Service
	// privacy is the privacy module (#29): the patient's access log, sharing grants and codes. Allowed is the check other
	// modules make before a facility other than the treating one reads a member's data.
	privacy *privacyservice.Service
	// view is the patient app's read-only view of records, vitals and lab results (#30).
	view *patientviewservice.Service
	// growth is the growth module (#32): staff measurements and the patient app's Buku KIA growth.
	growth *growthservice.Service
	// immunization is the immunization module (#33).
	immunization *immservice.Service
	// maternal is the maternal-child module (#34).
	maternal *matservice.Service
	// kia is the digital Buku KIA the mother fills in (#35).
	kia      *kiaservice.Service
	rxSigner *rxSigner
	// rxPlanner connects the prescriptions module to the pharmacy's stock (#60): main sets its svc field.
	rxPlanner *rxPlanner
	// rxSettings and rxNotices connect the pharmacy hand-off (#24) to the facilities and notifications modules; main sets
	// them (a stack built without them reads pharmacist_required as off and sends no notifications).
	rxSettings *rxSettings
	rxNotices  *rxNotices
	// bookingEvents tells the patient app about booking changes (#37); main sets its hub (a stack without it publishes nothing).
	bookingEvents *bookingEvents
}

// newClinicalStack builds the modules on pool and connects them. main and the wiring tests both use it, so a test
// exercises the connections production runs with. files is the files module (sketch images, ECG device files); nil leaves sketches
// unavailable (503 files_unavailable). appointmentOpts lets tests inject a clock.
func newClinicalStack(pool *pgxpool.Pool, rec audit.Recorder, files *filesservice.Service, appointmentOpts ...appointmentsservice.Option) clinicalStack {
	extras := &visitExtras{}
	events := &bookingEvents{}
	sch := newScheduling(pool, rec, nil, append([]appointmentsservice.Option{appointmentsservice.WithVisitExtras(extras), appointmentsservice.WithBookingEvents(events)}, appointmentOpts...))
	linkStatus := &patientLinkStatus{}
	patients := patientsservice.New(patientsstore.New(pool), rec, patientsservice.WithVisits(patientVisits{sch.appointments}), patientsservice.WithLinks(linkStatus))
	links := linksservice.New(linksstore.New(pool), rec, linksservice.WithPatients(linkPatients{patients}), linksservice.WithAppointments(linkAppointments{sch.appointments}))
	linkStatus.svc = links
	privacy := privacyservice.New(privacystore.New(pool), privacyMembers{links, familyservice.New(familystore.New(pool))}, rec)
	doctors := doctorsservice.New(doctorsstore.New(pool), rec)
	recordsStore := recordsstore.New(pool)
	// Labs (#20) sits beside records: it needs appointments (hold the visit at the lab) and patients, and both the queue
	// badge and the note's lab_order_ids read it back.
	// Results (#21) need the files module for an outside lab's document. Billing and the notifier stay unwired.
	var labOpts []labsservice.Option
	if files != nil {
		labOpts = append(labOpts, labsservice.WithFiles(labsFiles{files}))
	}
	labs := labsservice.New(labsstore.New(pool), rec, labsVisits{sch.appointments}, labsPatients{patients}, labOpts...)
	// Prescriptions (#22) need records (latest weight) and records shows them back (current medicines, prescription_ids),
	// so records gets them through a holder that is filled once the prescriptions service exists.
	rx := &rxHolder{}
	// The records trend charts (lab:<code>) and the chart summary read lab values through the labs service.
	recordOpts := []recordsservice.Option{recordsservice.WithDoctors(recordsDoctors{doctors}), recordsservice.WithVisitLinks(recordsLinks{recordsStore, labs, rx}), recordsservice.WithMedicines(rxMedicines{rx}),
		recordsservice.WithLabSeries(recordsLabs{labs}), recordsservice.WithLabChart(recordsLabs{labs})}
	if files != nil {
		recordOpts = append(recordOpts, recordsservice.WithSketchFiles(recordsFiles{files}), recordsservice.WithEcgFiles(recordsEcgFiles{recordsFiles{files}}))
	}
	records := recordsservice.New(recordsStore, rec, recordsVisits{sch.appointments, labs}, recordsPatients{patients}, recordOpts...)
	if files != nil {
		// Who may download the image of a sketch is the records module's decision (doctors of the sketch's facility).
		files.RegisterAuthorizer(sketchAttachedType, func(ctx context.Context, who authctx.Principal, f filesdomain.File) (bool, error) {
			return records.CanReadSketchFile(ctx, who, f.AttachedToID)
		})
		// The document of an outside lab's result: the staff roles that may read results, of the result's facility.
		files.RegisterAuthorizer(labResultAttachedType, func(ctx context.Context, who authctx.Principal, f filesdomain.File) (bool, error) {
			return labs.CanReadResultFile(ctx, who, f.AttachedToID)
		})
		// The device printout of an ECG: doctors of the recording's facility.
		files.RegisterAuthorizer(ecgAttachedType, func(ctx context.Context, who authctx.Principal, f filesdomain.File) (bool, error) {
			return records.CanReadEcgFile(ctx, who, f.AttachedToID)
		})
	}
	signer, planner := &rxSigner{}, &rxPlanner{}
	rxStore := rxstore.New(pool)
	// The safety engine (#23) reads the same reference data as the formulary endpoints; signing and POST /prescriptions/check
	// run the same function.
	settings, notices := &rxSettings{}, &rxNotices{}
	prescriptions := rxservice.New(rxStore, rec, rxVisits{sch.appointments}, rxPatients{patients},
		rxservice.WithSigner(signer), rxservice.WithWeights(rxWeights{records}),
		rxservice.WithReference(rxStore), rxservice.WithPatientReader(rxStore), rxservice.WithSafety(rxservice.NewSafety(rxStore, nil)),
		// The pharmacy hand-off (#24): the directory and the cross-facility queue are the prescriptions store's own queries.
		rxservice.WithPharmacies(rxStore), rxservice.WithPharmacyStore(rxStore), rxservice.WithSettings(settings), rxservice.WithNotifier(notices), rxservice.WithStockPlanner(planner))
	rx.svc = prescriptions
	extras.records, extras.labs = records, labs
	familySvc := familyservice.New(familystore.New(pool))
	view := patientviewservice.New(viewMembers{links, familySvc}, viewChart{patients, records, sch.appointments}, viewLabs{labs}, patientviewstore.New(pool), rec,
		patientviewservice.WithMedicines(viewRx{prescriptions}, patientviewstore.New(pool)))
	// The WHO tables are embedded and checked by the who package's tests: a failure here is a broken build, not a runtime condition.
	tables, err := growthwho.Load()
	if err != nil {
		panic(err)
	}
	growth := growthservice.New(growthstore.New(pool), growthPatients{patients}, tables, rec, growthservice.WithMembers(growthMembers{links, familySvc}))
	immunization := immservice.New(immstore.New(pool), immunizationPatients{patients}, rec, immservice.WithMembers(immunizationMembers{links, familySvc}))
	maternal := matservice.New(matstore.New(pool), maternalPatients{patients}, rec, matservice.WithMembers(maternalMembers{links, familySvc}))
	kia := kiaservice.New(kiastore.New(pool), kiaMembers{links, familySvc}, kiaPregnancies{maternal}, kiaGrants{privacy}, kiaBook{maternal, immunization, growth}, rec)
	return clinicalStack{kia: kia, maternal: maternal, immunization: immunization, growth: growth, view: view, scheduling: sch, patients: patients, links: links, privacy: privacy, records: records, labs: labs, rx: prescriptions, rxSigner: signer, rxPlanner: planner, rxSettings: settings, rxNotices: notices, bookingEvents: events}
}

// recordsVisits adapts the appointments service to the records module's Visits port.
type recordsVisits struct {
	svc  *appointmentsservice.Service
	labs *labsservice.Service
}

var _ recordsdomain.Visits = recordsVisits{}

func (v recordsVisits) Visit(ctx context.Context, facilityID, id string) (recordsdomain.VisitRef, error) {
	a, err := v.svc.Visit(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, appointmentsdomain.ErrNotFound) {
			return recordsdomain.VisitRef{}, recordsdomain.ErrNotFound
		}
		return recordsdomain.VisitRef{}, err
	}
	if a.Kind == appointmentsdomain.KindOpen {
		return recordsdomain.VisitRef{}, recordsdomain.ErrNotFound // an open walk-in block is not a visit
	}
	ref := recordsdomain.VisitRef{ID: a.ID, Status: a.Status, Date: a.Date}
	if a.Patient != nil {
		ref.PatientID = a.Patient.ID
	}
	return ref, nil
}

func (v recordsVisits) LocalDate(ctx context.Context, facilityID string, t time.Time) (string, error) {
	return v.svc.LocalDate(ctx, facilityID, t)
}

// OpenVisit is the visit the patient is in now, with the number of its lab orders still waiting for a result.
func (v recordsVisits) OpenVisit(ctx context.Context, facilityID, patientID string) (*recordsdomain.OpenVisit, error) {
	a, err := v.svc.OpenVisit(ctx, facilityID, patientID)
	if err != nil || a == nil {
		return nil, err
	}
	open := &recordsdomain.OpenVisit{VisitID: a.ID, Status: a.Status}
	counts, err := v.labs.VisitCounts(ctx, facilityID, []string{a.ID})
	if err != nil {
		return nil, err
	}
	open.WaitingForLabs = counts[a.ID].Pending
	return open, nil
}

// Complete finishes the visit as the signing doctor (the appointments service applies its own own-visit rule). A visit
// that is already done counts as completed, so a repeated sign request is harmless.
func (v recordsVisits) Complete(ctx context.Context, facilityID, doctorID, visitID string) error {
	_, err := v.svc.Complete(ctx, authctx.Principal{UserID: doctorID, FacilityID: facilityID, Role: "doctor"}, visitID)
	var invalid *appointmentsdomain.InvalidTransitionError
	if errors.As(err, &invalid) && invalid.From == appointmentsdomain.StatusDone {
		return nil
	}
	return err
}

// recordsDoctors adapts the doctors service to the records module's Doctors port (the default specialty of a note).
type recordsDoctors struct{ svc *doctorsservice.Service }

var _ recordsdomain.Doctors = recordsDoctors{}

func (d recordsDoctors) Specialty(ctx context.Context, facilityID, doctorID string) (string, error) {
	doc, err := d.svc.Get(ctx, authctx.Principal{UserID: doctorID, FacilityID: facilityID, Role: "doctor"}, doctorID)
	if err != nil {
		return "", err
	}
	return doc.Specialty, nil
}

// recordsPatients adapts the patients service to the records module's Patients port.
type recordsPatients struct{ svc *patientsservice.Service }

var _ recordsdomain.Patients = recordsPatients{}

func (p recordsPatients) Exists(ctx context.Context, facilityID, id string) (bool, error) {
	return p.svc.Exists(ctx, facilityID, id)
}

// Profile is the chart header projection of a patient.
func (p recordsPatients) Profile(ctx context.Context, facilityID, id string) (recordsdomain.PatientProfile, error) {
	pt, err := p.svc.Profile(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, patientsdomain.ErrNotFound) {
			return recordsdomain.PatientProfile{}, recordsdomain.ErrNotFound
		}
		return recordsdomain.PatientProfile{}, err
	}
	return recordsdomain.PatientProfile{ID: pt.ID, MRN: pt.MRN, FullName: pt.FullName, Sex: pt.Sex, BirthDate: pt.BirthDate.Format("2006-01-02"),
		GuardianName: pt.GuardianName, Phone: pt.Phone, PaymentType: pt.PaymentType, BPJSNumber: pt.BPJSNumber, Allergies: pt.Allergies}, nil
}

// visitExtras adapts the records and labs services to the appointments module's VisitExtras port: the vitals badge and
// the lab counts of the queue. They are set after construction because both services themselves need the appointments
// service (recordsVisits, labsVisits).
type visitExtras struct {
	records *recordsservice.Service
	labs    *labsservice.Service
}

var _ appointmentsdomain.VisitExtras = (*visitExtras)(nil)

func (e *visitExtras) VisitExtras(ctx context.Context, facilityID string, appointmentIDs []string) (map[string]appointmentsdomain.VisitExtra, error) {
	out := map[string]appointmentsdomain.VisitExtra{}
	if e.records != nil {
		sets, err := e.records.VitalsForVisits(ctx, facilityID, appointmentIDs)
		if err != nil {
			return nil, err
		}
		for id, v := range sets {
			w, at := v.WeightKg, v.MeasuredAt
			out[id] = appointmentsdomain.VisitExtra{Vitals: appointmentsdomain.VisitVitals{Recorded: true, WeightKg: &w, MeasuredAt: &at, MeasuredBy: v.MeasuredBy.FullName}}
		}
	}
	if e.labs != nil {
		counts, err := e.labs.VisitCounts(ctx, facilityID, appointmentIDs)
		if err != nil {
			return nil, err
		}
		for id, c := range counts {
			x := out[id]
			x.Labs = appointmentsdomain.VisitLabs{Pending: c.Pending, Total: c.Total}
			out[id] = x
		}
	}
	return out, nil
}

// sketchAttachedType is the files module's attached_to_type of a sketch image.
const sketchAttachedType = "sketch"

// recordsFiles adapts the files service to the records module's SketchFiles port.
type recordsFiles struct{ svc *filesservice.Service }

var _ recordsdomain.SketchFiles = recordsFiles{}

func notFound(err error) bool {
	return errors.Is(err, filesdomain.ErrNotFound) || errors.Is(err, filesdomain.ErrNotReady) ||
		errors.Is(err, filesdomain.ErrAlreadyAttached) || errors.Is(err, filesdomain.ErrNotAttachableNow)
}

func (f recordsFiles) Uploaded(ctx context.Context, userID, fileID string) (recordsdomain.FileInfo, error) {
	file, err := f.svc.Uploaded(ctx, authctx.Principal{UserID: userID}, fileID)
	if err != nil {
		if notFound(err) {
			return recordsdomain.FileInfo{}, recordsdomain.ErrNotFound
		}
		return recordsdomain.FileInfo{}, err
	}
	return recordsdomain.FileInfo{ID: file.ID, Purpose: file.Purpose, ContentType: file.ContentType, SizeBytes: file.SizeBytes}, nil
}

func (f recordsFiles) Attach(ctx context.Context, userID, fileID, sketchID string) error {
	if err := f.svc.Attach(ctx, userID, fileID, sketchAttachedType, sketchID); err != nil {
		if notFound(err) {
			return recordsdomain.ErrNotFound
		}
		return err
	}
	return nil
}

func (f recordsFiles) URL(ctx context.Context, facilityID, userID, role, fileID string) (string, time.Time, error) {
	d, err := f.svc.Get(ctx, authctx.Principal{UserID: userID, FacilityID: facilityID, Role: role}, fileID, "inline")
	if err != nil {
		return "", time.Time{}, err
	}
	return d.URL, d.ExpiresAt, nil
}

// ecgAttachedType is the files module's attached_to_type of an ECG device file (uploaded as a medical_document).
const ecgAttachedType = "ecg"

// recordsEcgFiles adapts the files service to the records module's EcgFiles port: the same checks as for sketch images,
// bound to a different kind of resource.
type recordsEcgFiles struct{ recordsFiles }

var _ recordsdomain.EcgFiles = recordsEcgFiles{}

func (f recordsEcgFiles) Attach(ctx context.Context, userID, fileID, ecgID string) error {
	if err := f.svc.Attach(ctx, userID, fileID, ecgAttachedType, ecgID); err != nil {
		if notFound(err) {
			return recordsdomain.ErrNotFound
		}
		return err
	}
	return nil
}

// recordsLinks answers VisitLinks: the sketches of a visit from the records store, its lab orders from the labs service
// and its prescriptions from the prescriptions service (signed, not void ones; a draft is private to its author).
type recordsLinks struct {
	store *recordsstore.Postgres
	labs  *labsservice.Service
	rx    *rxHolder
}

var _ recordsdomain.VisitLinks = recordsLinks{}

func (l recordsLinks) LinksForVisit(ctx context.Context, facilityID, visitID string) (recordsdomain.Links, error) {
	ids, err := l.store.SketchIDsForVisit(ctx, facilityID, visitID)
	if err != nil {
		return recordsdomain.Links{}, err
	}
	orders, err := l.labs.OrderIDsForVisit(ctx, facilityID, visitID)
	if err != nil {
		return recordsdomain.Links{}, err
	}
	rxIDs, err := l.rx.svc.PrescriptionIDsForVisit(ctx, facilityID, visitID)
	if err != nil {
		return recordsdomain.Links{}, err
	}
	return recordsdomain.Links{SketchIDs: ids, LabOrderIDs: orders, PrescriptionIDs: rxIDs}, nil
}
