package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

var _ domain.ReferralStore = (*Postgres)(nil)

const refCols = `id::text, direction, COALESCE(admission_id::text, ''), patient_name, age, sex, reason, urgent, facility_name, status, created_at,
	letter, ambulance, accepted_by, checks, declined_reason, summary_text, summary_read, COALESCE(admission_created_id::text, '')`

type letterJSON struct {
	Diagnosis string `json:"diagnosis"`
	Done      string `json:"done"`
	Medicines string `json:"medicines"`
	Allergy   string `json:"allergy"`
	SignedBy  string `json:"signed_by"`
}

type ambulanceJSON struct {
	Driver string `json:"driver"`
	Plate  string `json:"plate"`
	Crew   string `json:"crew"`
}

type checksJSON struct {
	Bed    bool `json:"bed"`
	Doctor bool `json:"doctor"`
}

func scanRef(r pgx.Row) (domain.Referral, error) {
	var ref domain.Referral
	var letter, amb, checks []byte
	var summary *string
	var read bool
	err := r.Scan(&ref.ID, &ref.Direction, &ref.AdmissionID, &ref.PatientName, &ref.Age, &ref.Sex, &ref.Reason, &ref.Urgent, &ref.Facility, &ref.Status, &ref.CreatedAt,
		&letter, &amb, &ref.AcceptedBy, &checks, &ref.DeclinedReason, &summary, &read, &ref.AdmissionCreatedID)
	if err != nil {
		return ref, err
	}
	if len(letter) > 0 {
		var l letterJSON
		if err := json.Unmarshal(letter, &l); err == nil {
			ref.Letter = &domain.Letter{Diagnosis: l.Diagnosis, Done: l.Done, Medicines: l.Medicines, Allergy: l.Allergy, SignedBy: l.SignedBy}
		}
	}
	if len(amb) > 0 {
		var a ambulanceJSON
		if err := json.Unmarshal(amb, &a); err == nil {
			ref.Ambulance = &domain.Ambulance{Driver: a.Driver, Plate: a.Plate, Crew: a.Crew}
		}
	}
	if ref.Direction == domain.RefIn && len(checks) > 0 {
		var c checksJSON
		if err := json.Unmarshal(checks, &c); err == nil {
			ref.Checks = &domain.RefChecks{Bed: c.Bed, Doctor: c.Doctor}
		}
	}
	if summary != nil {
		ref.Summary = &domain.HospitalSummary{Text: *summary, Read: read}
	}
	return ref, nil
}

func refEvent(ctx context.Context, tx pgx.Tx, facilityID, id string, at time.Time, text string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO referral_events (referral_id, facility_id, at, text) VALUES ($1::uuid, $2::uuid, $3, $4)`, id, facilityID, at, text); err != nil {
		return fmt.Errorf("referral event: %w", err)
	}
	return nil
}

func loadRefEvents(ctx context.Context, q queryer, facilityID string, list []domain.Referral) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	idx := map[string]int{}
	for i, r := range list {
		ids[i] = r.ID
		idx[r.ID] = i
		list[i].Events = []domain.Event{}
	}
	rows, err := q.Query(ctx, `SELECT referral_id::text, at, text FROM referral_events WHERE facility_id = $1::uuid AND referral_id = ANY($2::uuid[]) ORDER BY id`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("referral events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var e domain.Event
		if err := rows.Scan(&id, &e.At, &e.Text); err != nil {
			return fmt.Errorf("scan referral event: %w", err)
		}
		list[idx[id]].Events = append(list[idx[id]].Events, e)
	}
	return rows.Err()
}

func jsonOrNil(v any) any {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

// CreateReferral inserts a referral and its first event. A second open outgoing referral of the same stay is ErrReferralOpen.
func (s *Postgres) CreateReferral(ctx context.Context, facilityID string, n domain.NewReferral) (domain.Referral, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Referral{}, fmt.Errorf("create referral: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	status, first := domain.RefWaiting, "Request received from "+n.Facility
	var letter any
	if n.Direction == domain.RefOut {
		status, first = domain.RefLetterSent, "Letter sent to "+n.Facility
		l := n.Letter
		letter = jsonOrNil(letterJSON{Diagnosis: l.Diagnosis, Done: l.Done, Medicines: l.Medicines, Allergy: l.Allergy, SignedBy: l.SignedBy})
	}
	ref, err := scanRef(tx.QueryRow(ctx, `INSERT INTO referrals (facility_id, direction, admission_id, patient_name, age, sex, reason, urgent, facility_name, status, letter, created_by, created_at)
		VALUES ($1::uuid, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10, $11, $12::uuid, $13) RETURNING `+refCols,
		facilityID, n.Direction, n.AdmissionID, n.PatientName, n.Age, n.Sex, n.Reason, n.Urgent, n.Facility, status, letter, n.CreatedBy, n.Now))
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return domain.Referral{}, domain.ErrReferralOpen
	}
	if err != nil {
		return domain.Referral{}, fmt.Errorf("insert referral: %w", err)
	}
	if err := refEvent(ctx, tx, facilityID, ref.ID, n.Now, first); err != nil {
		return domain.Referral{}, err
	}
	list := []domain.Referral{ref}
	if err := loadRefEvents(ctx, tx, facilityID, list); err != nil {
		return domain.Referral{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Referral{}, fmt.Errorf("commit referral: %w", err)
	}
	return list[0], nil
}

// Referral returns one referral of the facility with its events.
func (s *Postgres) Referral(ctx context.Context, facilityID, id string) (domain.Referral, error) {
	ref, err := scanRef(s.pool.QueryRow(ctx, `SELECT `+refCols+` FROM referrals WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Referral{}, domain.ErrReferralNotFound
	}
	if err != nil {
		return domain.Referral{}, fmt.Errorf("get referral: %w", err)
	}
	list := []domain.Referral{ref}
	if err := loadRefEvents(ctx, s.pool, facilityID, list); err != nil {
		return domain.Referral{}, err
	}
	return list[0], nil
}

// ListReferrals pages referrals, newest first.
func (s *Postgres) ListReferrals(ctx context.Context, facilityID string, f domain.ReferralFilter) ([]domain.Referral, string, error) {
	var curAt *time.Time
	var curID *string
	if f.Cursor != "" {
		t, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		curAt, curID = &t, &id
	}
	rows, err := s.pool.Query(ctx, `SELECT `+refCols+` FROM referrals
		WHERE facility_id = $1::uuid AND ($2 = '' OR direction = $2) AND ($3 = '' OR status = $3) AND ($4 = '' OR admission_id = NULLIF($4, '')::uuid)
		  AND (NOT $5 OR status IN ('letter_sent', 'accepted_by_hospital', 'ambulance_on_the_way', 'waiting_for_you'))
		  AND ($6::timestamptz IS NULL OR (created_at, id) < ($6, $7::uuid))
		ORDER BY created_at DESC, id DESC LIMIT $8`, facilityID, f.Direction, f.Status, f.AdmissionID, f.OpenOnly, curAt, curID, f.Limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list referrals: %w", err)
	}
	var out []domain.Referral
	for rows.Next() {
		r, err := scanRef(rows)
		if err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("scan referral: %w", err)
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		next = encodeCursor(out[len(out)-1].CreatedAt, out[len(out)-1].ID)
	}
	if out == nil {
		out = []domain.Referral{}
	}
	return out, next, loadRefEvents(ctx, s.pool, facilityID, out)
}

func lockRef(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.Referral, error) {
	r, err := scanRef(tx.QueryRow(ctx, `SELECT `+refCols+` FROM referrals WHERE id::text = $1 AND facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, domain.ErrReferralNotFound
	}
	if err != nil {
		return r, fmt.Errorf("lock referral: %w", err)
	}
	return r, nil
}

// transition runs fn on a locked referral of the given direction and required statuses, then returns the fresh referral.
func (s *Postgres) refTransition(ctx context.Context, facilityID, id, direction string, from []string, fn func(tx pgx.Tx, r domain.Referral) error) (domain.Referral, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Referral{}, fmt.Errorf("referral transition: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := lockRef(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Referral{}, err
	}
	ok := r.Direction == direction
	if ok && from != nil {
		ok = false
		for _, f := range from {
			ok = ok || r.Status == f
		}
	}
	if !ok {
		if r.Direction != direction {
			return domain.Referral{}, domain.ErrReferralNotFound
		}
		return domain.Referral{}, domain.ErrBadTransition
	}
	if err := fn(tx, r); err != nil {
		return domain.Referral{}, err
	}
	out, err := scanRef(tx.QueryRow(ctx, `SELECT `+refCols+` FROM referrals WHERE id = $1::uuid`, id))
	if err != nil {
		return domain.Referral{}, fmt.Errorf("reread referral: %w", err)
	}
	list := []domain.Referral{out}
	if err := loadRefEvents(ctx, tx, facilityID, list); err != nil {
		return domain.Referral{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Referral{}, fmt.Errorf("commit referral: %w", err)
	}
	return list[0], nil
}

func setStatus(ctx context.Context, tx pgx.Tx, id, status string, extra string, args ...any) error {
	q := `UPDATE referrals SET status = $2` + extra + ` WHERE id = $1::uuid`
	if _, err := tx.Exec(ctx, q, append([]any{id, status}, args...)...); err != nil {
		return fmt.Errorf("set referral status: %w", err)
	}
	return nil
}

// HospitalAccepts records the receiving hospital's acceptance.
func (s *Postgres) HospitalAccepts(ctx context.Context, facilityID, id, acceptedBy string, now time.Time) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefOut, []string{domain.RefLetterSent}, func(tx pgx.Tx, r domain.Referral) error {
		if err := setStatus(ctx, tx, id, domain.RefHospitalAccepted, ", accepted_by = $3", acceptedBy); err != nil {
			return err
		}
		return refEvent(ctx, tx, facilityID, id, now, r.Facility+" accepts, "+acceptedBy)
	})
}

// Dispatch records the ambulance leaving.
func (s *Postgres) Dispatch(ctx context.Context, facilityID, id string, a domain.Ambulance, now time.Time) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefOut, []string{domain.RefHospitalAccepted}, func(tx pgx.Tx, r domain.Referral) error {
		if err := setStatus(ctx, tx, id, domain.RefAmbulance, ", ambulance = $3", jsonOrNil(ambulanceJSON{Driver: a.Driver, Plate: a.Plate, Crew: a.Crew})); err != nil {
			return err
		}
		return refEvent(ctx, tx, facilityID, id, now, "Ambulance on the way, "+a.Driver+" ("+a.Plate+")")
	})
}

// ReferralArrived marks the patient arrived and, atomically, discharges the linked active stay: the bed goes to cleaning and no
// unpaid-bill blocker applies.
func (s *Postgres) ReferralArrived(ctx context.Context, facilityID, id, byName string, now time.Time) (domain.ArrivedResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.ArrivedResult{}, fmt.Errorf("referral arrived: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := facilityLock(ctx, tx, facilityID); err != nil {
		return domain.ArrivedResult{}, err
	}
	r, err := lockRef(ctx, tx, facilityID, id)
	if err != nil {
		return domain.ArrivedResult{}, err
	}
	if r.Direction != domain.RefOut {
		return domain.ArrivedResult{}, domain.ErrReferralNotFound
	}
	if r.Status != domain.RefAmbulance {
		return domain.ArrivedResult{}, domain.ErrBadTransition
	}
	if err := setStatus(ctx, tx, id, domain.RefArrived, ""); err != nil {
		return domain.ArrivedResult{}, err
	}
	if err := refEvent(ctx, tx, facilityID, id, now, "Patient arrived at "+r.Facility); err != nil {
		return domain.ArrivedResult{}, err
	}
	var adm *domain.Admission
	if r.AdmissionID != "" {
		a, err := lockAdmission(ctx, tx, facilityID, r.AdmissionID)
		if err != nil {
			return domain.ArrivedResult{}, err
		}
		if a.Status == domain.Admitted {
			note := domain.LeaveNoteFor(r.Facility, r.Reason)
			if _, err := tx.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = $3, discharge_note = $4, discharge_today = false WHERE id = $1::uuid AND facility_id = $2::uuid`, a.ID, facilityID, now, note); err != nil {
				return domain.ArrivedResult{}, fmt.Errorf("close admission: %w", err)
			}
			if a.BedID != "" {
				if _, err := tx.Exec(ctx, `UPDATE beds SET status = 'cleaning', reason = NULL, status_since = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, a.BedID, facilityID, now); err != nil {
					return domain.ArrivedResult{}, fmt.Errorf("release bed: %w", err)
				}
			}
			if err := addEvent(ctx, tx, facilityID, a.ID, byName, "Referred to "+r.Facility+". "+r.Reason, now); err != nil {
				return domain.ArrivedResult{}, err
			}
		}
		out, err := scanAdm(tx.QueryRow(ctx, `SELECT `+admCols+` FROM admissions WHERE id = $1::uuid AND facility_id = $2::uuid`, a.ID, facilityID))
		if err != nil {
			return domain.ArrivedResult{}, fmt.Errorf("reread admission: %w", err)
		}
		adm = &out
	}
	out, err := scanRef(tx.QueryRow(ctx, `SELECT `+refCols+` FROM referrals WHERE id = $1::uuid`, id))
	if err != nil {
		return domain.ArrivedResult{}, fmt.Errorf("reread referral: %w", err)
	}
	list := []domain.Referral{out}
	if err := loadRefEvents(ctx, tx, facilityID, list); err != nil {
		return domain.ArrivedResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.ArrivedResult{}, fmt.Errorf("commit arrived: %w", err)
	}
	return domain.ArrivedResult{Referral: list[0], Admission: adm}, nil
}

// AddReferralSummary stores the hospital's summary, once, after arrival.
func (s *Postgres) AddReferralSummary(ctx context.Context, facilityID, id, text string, now time.Time) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefOut, []string{domain.RefArrived}, func(tx pgx.Tx, r domain.Referral) error {
		if r.Summary != nil {
			return domain.ErrBadTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE referrals SET summary_text = $2, summary_read = false WHERE id = $1::uuid`, id, text); err != nil {
			return fmt.Errorf("add summary: %w", err)
		}
		return refEvent(ctx, tx, facilityID, id, now, "Summary received from "+r.Facility)
	})
}

// ReadReferralSummary marks the summary read.
func (s *Postgres) ReadReferralSummary(ctx context.Context, facilityID, id string) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefOut, nil, func(tx pgx.Tx, r domain.Referral) error {
		if r.Summary == nil {
			return domain.ErrBadTransition
		}
		_, err := tx.Exec(ctx, `UPDATE referrals SET summary_read = true WHERE id = $1::uuid`, id)
		return err
	})
}

// CancelReferral cancels an outgoing referral that has not left yet.
func (s *Postgres) CancelReferral(ctx context.Context, facilityID, id string, now time.Time) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefOut, []string{domain.RefLetterSent, domain.RefHospitalAccepted}, func(tx pgx.Tx, r domain.Referral) error {
		if err := setStatus(ctx, tx, id, domain.RefCancelled, ""); err != nil {
			return err
		}
		return refEvent(ctx, tx, facilityID, id, now, "Referral cancelled")
	})
}

// SetReferralChecks sets the bed and doctor confirmations of an unanswered incoming referral.
func (s *Postgres) SetReferralChecks(ctx context.Context, facilityID, id string, c domain.RefChecks) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefIn, []string{domain.RefWaiting}, func(tx pgx.Tx, r domain.Referral) error {
		_, err := tx.Exec(ctx, `UPDATE referrals SET checks = $2 WHERE id = $1::uuid`, id, jsonOrNil(checksJSON{Bed: c.Bed, Doctor: c.Doctor}))
		return err
	})
}

// AcceptReferral creates the stay and answers the referral in one transaction.
func (s *Postgres) AcceptReferral(ctx context.Context, facilityID, id string, rec domain.AdmitRecord) (domain.Referral, domain.Admission, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Referral{}, domain.Admission{}, fmt.Errorf("accept referral: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := facilityLock(ctx, tx, facilityID); err != nil {
		return domain.Referral{}, domain.Admission{}, err
	}
	r, err := lockRef(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Referral{}, domain.Admission{}, err
	}
	if r.Direction != domain.RefIn {
		return domain.Referral{}, domain.Admission{}, domain.ErrReferralNotFound
	}
	if r.Status != domain.RefWaiting {
		return domain.Referral{}, domain.Admission{}, domain.ErrBadTransition
	}
	if r.Checks == nil || !r.Checks.Bed || !r.Checks.Doctor {
		return domain.Referral{}, domain.Admission{}, domain.ErrChecksNotConfirmed
	}
	rec.Snapshot = domain.Snapshot{Name: r.PatientName, Age: r.Age, Sex: r.Sex}
	rec.Source, rec.SourceRef, rec.Diagnosis = domain.SourceReferral, r.ID, r.Reason
	adm, err := admitTx(ctx, tx, facilityID, rec)
	if err != nil {
		return domain.Referral{}, domain.Admission{}, err
	}
	if err := setStatus(ctx, tx, id, domain.RefAccepted, ", admission_created_id = $3::uuid", adm.ID); err != nil {
		return domain.Referral{}, domain.Admission{}, err
	}
	if err := refEvent(ctx, tx, facilityID, id, rec.Now, "Accepted, admitted to bed "+adm.BedName); err != nil {
		return domain.Referral{}, domain.Admission{}, err
	}
	out, err := scanRef(tx.QueryRow(ctx, `SELECT `+refCols+` FROM referrals WHERE id = $1::uuid`, id))
	if err != nil {
		return domain.Referral{}, domain.Admission{}, fmt.Errorf("reread referral: %w", err)
	}
	out.Bed = adm.BedName
	list := []domain.Referral{out}
	if err := loadRefEvents(ctx, tx, facilityID, list); err != nil {
		return domain.Referral{}, domain.Admission{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Referral{}, domain.Admission{}, fmt.Errorf("commit accept: %w", err)
	}
	return list[0], adm, nil
}

// DeclineReferral answers an incoming referral with a refusal.
func (s *Postgres) DeclineReferral(ctx context.Context, facilityID, id, reason string, now time.Time) (domain.Referral, error) {
	return s.refTransition(ctx, facilityID, id, domain.RefIn, []string{domain.RefWaiting}, func(tx pgx.Tx, r domain.Referral) error {
		if err := setStatus(ctx, tx, id, domain.RefDeclined, ", declined_reason = $3", reason); err != nil {
			return err
		}
		return refEvent(ctx, tx, facilityID, id, now, "Declined: "+reason)
	})
}
