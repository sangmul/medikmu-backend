// Package store is the PostgreSQL implementation of the appointments module's domain.Store.
//
// Display names and the facility time zone come from the users, patients and facilities tables with read-only joins,
// the same deliberate shortcut the doctors and schedule stores take; every join is also filtered by facility. Every
// query filters by facility_id.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

// Postgres implements domain.Store on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const (
	pgUniqueViolation    = "23505"
	pgExclusionViolation = "23P01"
	pgDeadlockDetected   = "40P01"
	overlapConstraint    = "appointments_no_overlap"
	codeIndex            = "appointments_booking_code_uidx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const selectCols = `
	SELECT a.id::text, a.facility_id::text, a.doctor_user_id::text, du.full_name,
	       COALESCE(a.patient_id::text, ''), COALESCE(p.full_name, ''), COALESCE(p.mrn, ''), p.birth_date, COALESCE(p.sex, ''), COALESCE(p.allergies, '{}'),
	       a.requested_patient, COALESCE(a.family_member_id::text, ''), COALESCE(a.booked_by_user_id::text, ''),
	       a.starts_at, a.ends_at, a.minutes, a.kind, a.visit_type, a.status, a.reason, a.note, COALESCE(a.room, ''),
	       COALESCE(a.booking_code, ''), a.source, a.reminder_requested, COALESCE(a.reason_code, ''), a.reason_note, a.fee_amount, COALESCE(a.cancel_reason, ''), a.checked_in_at, a.called_at, a.call_count, a.call_seq, a.in_room_at, a.completed_at,
	       COALESCE(a.created_by::text, ''),
	       a.created_at, a.updated_at
	FROM appointments a
	JOIN users du ON du.id = a.doctor_user_id
	LEFT JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id`

func scan(row pgx.Row) (domain.Appointment, error) {
	var a domain.Appointment
	var patientID, patientName, mrn, sex string
	var birth *time.Time
	var allergies []string
	var requested []byte
	err := row.Scan(&a.ID, &a.FacilityID, &a.Doctor.ID, &a.Doctor.FullName,
		&patientID, &patientName, &mrn, &birth, &sex, &allergies,
		&requested, &a.FamilyMemberID, &a.BookedByUserID,
		&a.StartsAt, &a.EndsAt, &a.Minutes, &a.Kind, &a.VisitType, &a.Status, &a.Reason, &a.Note, &a.Room,
		&a.BookingCode, &a.Source, &a.ReminderRequested, &a.ReasonCode, &a.ReasonNote, &a.FeeAmount, &a.CancelReason, &a.CheckedInAt, &a.CalledAt, &a.CallCount, &a.CallSeq, &a.InRoomAt, &a.CompletedAt, &a.CreatedBy,
		&a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return domain.Appointment{}, err
	}
	if patientID != "" {
		ref := &domain.PatientRef{ID: patientID, FullName: patientName, MRN: mrn, Sex: sex, Allergies: allergies}
		if birth != nil {
			ref.BirthDate = *birth
		}
		a.Patient = ref
	}
	if len(requested) > 0 {
		var r domain.RequestedPatient
		if err := json.Unmarshal(requested, &r); err != nil {
			return domain.Appointment{}, fmt.Errorf("decode requested patient: %w", err)
		}
		a.RequestedPatient = &r
	}
	return a, nil
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Postgres) Timezone(ctx context.Context, facilityID string) (string, error) {
	var tz string
	err := s.pool.QueryRow(ctx, `SELECT timezone FROM facilities WHERE id = $1`, facilityID).Scan(&tz)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("facility time zone: %w", err)
	}
	return tz, nil
}

func (s *Postgres) Doctor(ctx context.Context, facilityID, doctorID string) (domain.Person, error) {
	if !uuidRe.MatchString(doctorID) {
		return domain.Person{}, domain.ErrDoctorNotFound
	}
	var p domain.Person
	err := s.pool.QueryRow(ctx, `
		SELECT u.id::text, u.full_name FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.facility_id = $1 AND m.role = 'doctor' AND m.user_id = $2 LIMIT 1`, facilityID, doctorID).Scan(&p.ID, &p.FullName)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Person{}, domain.ErrDoctorNotFound
	}
	if err != nil {
		return domain.Person{}, fmt.Errorf("get doctor: %w", err)
	}
	return p, nil
}

// Create inserts the appointment and its first event in one transaction. The insert itself checks that the doctor is
// a doctor member of the facility and that the patient belongs to it and is not archived.
func (s *Postgres) Create(ctx context.Context, a domain.Appointment, actorID string) (domain.Appointment, error) {
	if err := validateIDs(a); err != nil {
		return domain.Appointment{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Appointment{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, err := insertAppointment(ctx, tx, a, actorID)
	// The follow-up lookups below use the pool: release this transaction's connection first, or concurrent
	// conflicts each hold one connection while waiting for a second and a small pool deadlocks.
	if err != nil {
		_ = tx.Rollback(ctx)
		return domain.Appointment{}, s.mapInsertErr(ctx, err, a)
	}
	created, err := scan(tx.QueryRow(ctx, selectCols+` WHERE a.facility_id = $1 AND a.id = $2`, a.FacilityID, id))
	if err != nil {
		return domain.Appointment{}, fmt.Errorf("reload appointment: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Appointment{}, fmt.Errorf("commit: %w", err)
	}
	return created, nil
}

func validateIDs(a domain.Appointment) error {
	if !uuidRe.MatchString(a.Doctor.ID) {
		return domain.ErrDoctorNotFound
	}
	if a.Patient != nil && !uuidRe.MatchString(a.Patient.ID) {
		return domain.ErrPatientNotFound
	}
	return nil
}

// insertAppointment inserts the row and its first event on tx and returns the new id. It returns the raw error
// (pgx.ErrNoRows when a guard refused, or a pg error) so the caller can end the transaction before mapping it:
// mapping uses the pool.
func insertAppointment(ctx context.Context, tx pgx.Tx, a domain.Appointment, actorID string) (string, error) {
	var patientID *string
	if a.Patient != nil {
		patientID = nullable(a.Patient.ID)
	}
	var requested []byte
	if a.RequestedPatient != nil {
		b, err := json.Marshal(a.RequestedPatient)
		if err != nil {
			return "", fmt.Errorf("encode requested patient: %w", err)
		}
		requested = b
	}
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO appointments (facility_id, doctor_user_id, patient_id, requested_patient, booked_by_user_id, family_member_id,
			starts_at, minutes, kind, visit_type, reason, note, room, booking_code, source, reminder_requested, created_by,
			reason_code, reason_note, fee_amount)
		SELECT $1, $2, $3, $4::jsonb, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20
		WHERE EXISTS (SELECT 1 FROM memberships WHERE facility_id = $1 AND role = 'doctor' AND user_id = $2)
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM patients WHERE id = $3 AND facility_id = $1 AND archived_at IS NULL))
		RETURNING id::text`,
		a.FacilityID, a.Doctor.ID, patientID, requested, nullable(a.BookedByUserID), nullable(a.FamilyMemberID),
		a.StartsAt, a.Minutes, a.Kind, a.VisitType, a.Reason, a.Note, nullable(a.Room), nullable(a.BookingCode), a.Source,
		a.ReminderRequested, nullable(actorID), nullable(a.ReasonCode), a.ReasonNote, a.FeeAmount).Scan(&id)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO appointment_events (facility_id, appointment_id, status, at, actor_id)
		VALUES ($1, $2, 'booked', now(), $3)`, a.FacilityID, id, nullable(actorID)); err != nil {
		return "", fmt.Errorf("insert appointment event: %w", err)
	}
	return id, nil
}

// mapInsertErr maps the error of insertAppointment to a domain error. Call it with no transaction open.
func (s *Postgres) mapInsertErr(ctx context.Context, err error, a domain.Appointment) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return s.whyNotInserted(ctx, a)
	}
	return s.mapWriteErr(ctx, err, "insert appointment", a.FacilityID, a.Doctor.ID, a.StartsAt, a.Minutes, "")
}

// whyNotInserted tells which guard of the insert refused: the doctor or the patient.
func (s *Postgres) whyNotInserted(ctx context.Context, a domain.Appointment) error {
	if _, err := s.Doctor(ctx, a.FacilityID, a.Doctor.ID); err != nil {
		return err
	}
	return domain.ErrPatientNotFound
}

// mapWriteErr turns constraint violations into domain errors. For an overlap it looks up the other visit (excluding
// excludeID, the appointment being moved) so the caller can say where the clash is, without any patient data.
func (s *Postgres) mapWriteErr(ctx context.Context, err error, what, facilityID, doctorID string, start time.Time, minutes int, excludeID string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		// Two requests inserting overlapping ranges can also deadlock on the exclusion constraint; Postgres aborts one of them. For a
		// write of an appointment that is the same answer as losing the race: the slot is taken (409), never a 500.
		case (pgErr.Code == pgExclusionViolation && pgErr.ConstraintName == overlapConstraint) || pgErr.Code == pgDeadlockDetected:
			e := &domain.SlotTakenError{}
			qerr := s.pool.QueryRow(ctx, `
				SELECT a.id::text, to_char(a.starts_at AT TIME ZONE f.timezone, 'HH24:MI')
				FROM appointments a JOIN facilities f ON f.id = a.facility_id
				WHERE a.facility_id = $1 AND a.doctor_user_id = $2 AND a.status NOT IN ('cancelled', 'no_show') AND a.kind <> 'open'
				  AND tstzrange(a.starts_at, a.ends_at) && tstzrange($3::timestamptz, appointment_end($3::timestamptz, $4::int))
				  AND ($5::uuid IS NULL OR a.id <> $5::uuid)
				ORDER BY a.starts_at LIMIT 1`, facilityID, doctorID, start, minutes, nullable(excludeID)).Scan(&e.ConflictID, &e.ConflictTime)
			if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
				return fmt.Errorf("look up conflicting appointment: %w", qerr)
			}
			return e
		case pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == codeIndex:
			return domain.ErrCodeTaken
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Appointment, error) {
	if !uuidRe.MatchString(id) {
		return domain.Appointment{}, domain.ErrNotFound
	}
	a, err := scan(s.pool.QueryRow(ctx, selectCols+` WHERE a.facility_id = $1 AND a.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Appointment{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Appointment{}, fmt.Errorf("get appointment: %w", err)
	}
	return a, nil
}

func (s *Postgres) Events(ctx context.Context, facilityID, id string) ([]domain.Event, error) {
	if !uuidRe.MatchString(id) {
		return []domain.Event{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT e.status, e.at, COALESCE(e.actor_id::text, ''), COALESCE(u.full_name, '')
		FROM appointment_events e LEFT JOIN users u ON u.id = e.actor_id
		WHERE e.facility_id = $1 AND e.appointment_id = $2
		ORDER BY e.at, e.id`, facilityID, id)
	if err != nil {
		return nil, fmt.Errorf("list appointment events: %w", err)
	}
	defer rows.Close()
	out := []domain.Event{}
	for rows.Next() {
		var e domain.Event
		var actorID, actorName string
		if err := rows.Scan(&e.Status, &e.At, &actorID, &actorName); err != nil {
			return nil, fmt.Errorf("scan appointment event: %w", err)
		}
		if actorID != "" {
			e.Actor = &domain.Person{ID: actorID, FullName: actorName}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Postgres) Update(ctx context.Context, facilityID, id string, ch domain.Change) (domain.Appointment, error) {
	cur, err := s.Get(ctx, facilityID, id)
	if err != nil {
		return domain.Appointment{}, err
	}
	if ch.DoctorID != nil && !uuidRe.MatchString(*ch.DoctorID) {
		return domain.Appointment{}, domain.ErrDoctorNotFound
	}
	var room *string
	setRoom := ch.Room != nil
	if setRoom {
		room = nullable(*ch.Room)
	}
	var newID string
	err = s.pool.QueryRow(ctx, `
		UPDATE appointments SET
			doctor_user_id = COALESCE($3::uuid, doctor_user_id),
			starts_at      = COALESCE($4::timestamptz, starts_at),
			minutes        = COALESCE($5::int, minutes),
			reason         = COALESCE($6::text, reason),
			note           = COALESCE($7::text, note),
			room           = CASE WHEN $8::boolean THEN $9::text ELSE room END,
			updated_at     = now()
		WHERE facility_id = $1 AND id = $2 AND ($10::boolean = false OR status = 'booked')
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM memberships WHERE facility_id = $1 AND role = 'doctor' AND user_id = $3::uuid))
		RETURNING id::text`,
		facilityID, id, ch.DoctorID, ch.StartsAt, ch.Minutes, ch.Reason, ch.Note, setRoom, room, ch.RequireBooked).Scan(&newID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Re-read to tell what refused: status changed meanwhile, or the new doctor is not a doctor here.
		now, gerr := s.Get(ctx, facilityID, id)
		switch {
		case gerr != nil:
			return domain.Appointment{}, gerr
		case ch.RequireBooked && now.Status != domain.StatusBooked:
			return domain.Appointment{}, domain.ErrNotMovable
		default:
			return domain.Appointment{}, domain.ErrDoctorNotFound
		}
	}
	if err != nil {
		doctor, start, minutes := cur.Doctor.ID, cur.StartsAt, cur.Minutes
		if ch.DoctorID != nil {
			doctor = *ch.DoctorID
		}
		if ch.StartsAt != nil {
			start = *ch.StartsAt
		}
		if ch.Minutes != nil {
			minutes = *ch.Minutes
		}
		return domain.Appointment{}, s.mapWriteErr(ctx, err, "update appointment", facilityID, doctor, start, minutes, id)
	}
	return s.Get(ctx, facilityID, newID)
}

func (s *Postgres) Cancel(ctx context.Context, facilityID, id, actorID, reason string, at time.Time) (domain.Appointment, error) {
	if !uuidRe.MatchString(id) {
		return domain.Appointment{}, domain.ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Appointment{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var got string
	err = tx.QueryRow(ctx, `
		UPDATE appointments SET status = 'cancelled', cancelled_at = $3, cancel_reason = $4, updated_at = now()
		WHERE facility_id = $1 AND id = $2 AND status IN ('booked', 'waiting')
		RETURNING id::text`, facilityID, id, at, nullable(reason)).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		cur, gerr := s.Get(ctx, facilityID, id)
		switch {
		case gerr != nil:
			return domain.Appointment{}, gerr
		case cur.Status == domain.StatusCancelled:
			return cur, nil
		default:
			return domain.Appointment{}, domain.ErrNotCancellable
		}
	}
	if err != nil {
		return domain.Appointment{}, fmt.Errorf("cancel appointment: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO appointment_events (facility_id, appointment_id, status, at, actor_id, note)
		VALUES ($1, $2, 'cancelled', $3, $4, '')`, facilityID, id, at, nullable(actorID)); err != nil {
		return domain.Appointment{}, fmt.Errorf("insert appointment event: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Appointment{}, fmt.Errorf("commit: %w", err)
	}
	return s.Get(ctx, facilityID, id)
}

func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Appointment, error) {
	if (f.DoctorID != "" && !uuidRe.MatchString(f.DoctorID)) || (f.PatientID != "" && !uuidRe.MatchString(f.PatientID)) {
		return []domain.Appointment{}, nil // an id that cannot exist matches nothing
	}
	var curAt *time.Time
	var curID *string
	if f.Cursor != nil {
		curAt, curID = &f.Cursor.StartsAt, &f.Cursor.ID
	}
	statuses, kinds := f.Statuses, f.Kinds
	if statuses == nil {
		statuses = []string{}
	}
	if kinds == nil {
		kinds = []string{}
	}
	rows, err := s.pool.Query(ctx, selectCols+`
		WHERE a.facility_id = $1 AND a.starts_at >= $2 AND a.starts_at < $3
		  AND ($4::uuid IS NULL OR a.doctor_user_id = $4::uuid)
		  AND ($5::uuid IS NULL OR a.patient_id = $5::uuid)
		  AND (cardinality($6::text[]) = 0 OR a.status = ANY($6::text[]))
		  AND (cardinality($7::text[]) = 0 OR a.kind = ANY($7::text[]))
		  AND ($8::timestamptz IS NULL OR (a.starts_at, a.id) > ($8::timestamptz, $9::uuid))
		ORDER BY a.starts_at, a.id
		LIMIT $10`, facilityID, f.From, f.To, nullable(f.DoctorID), nullable(f.PatientID), statuses, kinds, curAt, curID, f.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("list appointments: %w", err)
	}
	defer rows.Close()
	out := []domain.Appointment{}
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan appointment: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Postgres) Counts(ctx context.Context, facilityID, tz string, from, to time.Time, doctorID string) ([]domain.DayCount, error) {
	if doctorID != "" && !uuidRe.MatchString(doctorID) {
		return []domain.DayCount{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT to_char(starts_at AT TIME ZONE $4::text, 'YYYY-MM-DD') AS day, count(*)::int
		FROM appointments
		WHERE facility_id = $1 AND starts_at >= $2 AND starts_at < $3
		  AND kind <> 'open' AND status NOT IN ('cancelled', 'no_show')
		  AND ($5::uuid IS NULL OR doctor_user_id = $5::uuid)
		GROUP BY day ORDER BY day`, facilityID, from, to, tz, nullable(doctorID))
	if err != nil {
		return nil, fmt.Errorf("count appointments: %w", err)
	}
	defer rows.Close()
	out := []domain.DayCount{}
	for rows.Next() {
		var d domain.DayCount
		if err := rows.Scan(&d.Date, &d.Count); err != nil {
			return nil, fmt.Errorf("scan appointment count: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Postgres) Busy(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.Interval, error) {
	if !uuidRe.MatchString(doctorID) {
		return []domain.Interval{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT starts_at, ends_at FROM appointments
		WHERE facility_id = $1 AND doctor_user_id = $2 AND kind <> 'open' AND status NOT IN ('cancelled', 'no_show')
		  AND starts_at < $4 AND ends_at > $3
		ORDER BY starts_at`, facilityID, doctorID, from, to)
	if err != nil {
		return nil, fmt.Errorf("list busy intervals: %w", err)
	}
	defer rows.Close()
	out := []domain.Interval{}
	for rows.Next() {
		var iv domain.Interval
		if err := rows.Scan(&iv.Start, &iv.End); err != nil {
			return nil, fmt.Errorf("scan busy interval: %w", err)
		}
		out = append(out, iv)
	}
	return out, rows.Err()
}

func (s *Postgres) Booked(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.BookedVisit, error) {
	if !uuidRe.MatchString(doctorID) {
		return []domain.BookedVisit{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.id::text, a.starts_at, a.minutes, COALESCE(p.full_name, a.requested_patient->>'full_name', ''), a.reason, a.status
		FROM appointments a LEFT JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
		WHERE a.facility_id = $1 AND a.doctor_user_id = $2 AND a.kind <> 'open' AND a.status = 'booked'
		  AND a.starts_at >= $3 AND a.starts_at < $4
		ORDER BY a.starts_at`, facilityID, doctorID, from, to)
	if err != nil {
		return nil, fmt.Errorf("list booked visits: %w", err)
	}
	defer rows.Close()
	out := []domain.BookedVisit{}
	for rows.Next() {
		var v domain.BookedVisit
		if err := rows.Scan(&v.ID, &v.StartsAt, &v.Minutes, &v.PatientName, &v.Reason, &v.Status); err != nil {
			return nil, fmt.Errorf("scan booked visit: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// PatientVisits is one grouped query for all the patients of a page: no N+1.
func (s *Postgres) PatientVisits(ctx context.Context, facilityID, tz string, patientIDs []string, now time.Time) (map[string]domain.PatientVisits, error) {
	ids := make([]string, 0, len(patientIDs))
	for _, id := range patientIDs {
		if uuidRe.MatchString(id) {
			ids = append(ids, id)
		}
	}
	out := map[string]domain.PatientVisits{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT patient_id::text,
		       min(starts_at) FILTER (WHERE starts_at > $3 AND status NOT IN ('cancelled', 'no_show', 'done')),
		       to_char((max(COALESCE(completed_at, starts_at)) FILTER (WHERE status = 'done')) AT TIME ZONE $4::text, 'YYYY-MM-DD')
		FROM appointments
		WHERE facility_id = $1 AND patient_id = ANY($2::text[]::uuid[]) AND kind <> 'open'
		GROUP BY patient_id`, facilityID, ids, now, tz)
	if err != nil {
		return nil, fmt.Errorf("patient visits: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var next *time.Time
		var last *string
		if err := rows.Scan(&id, &next, &last); err != nil {
			return nil, fmt.Errorf("scan patient visits: %w", err)
		}
		v := domain.PatientVisits{NextAppointmentAt: next}
		if last != nil {
			v.LastVisitDate = *last
		}
		out[id] = v
	}
	return out, rows.Err()
}
