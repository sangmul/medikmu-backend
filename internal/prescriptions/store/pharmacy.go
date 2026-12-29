package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/platform/db"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var (
	_ domain.PharmacyStore = (*Postgres)(nil)
	_ domain.Pharmacies    = (*Postgres)(nil)
)

func scanItemCompound(it domain.Item, raw []byte) (domain.Item, error) {
	var c domain.Compound
	if err := json.Unmarshal(raw, &c); err != nil {
		return it, fmt.Errorf("compound of item %s: %w", it.ID, err)
	}
	it.Compound = &c
	return it, nil
}

// queryer is what a pool and a transaction share.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// --- directory ---

// ownPharmacy is the condition under which a facility is its own pharmacy: a clinic of class pratama or utama has an
// in-house pharmacy inside the same facility (class bersama, solo doctors and pharmacies do not). It is the only case in
// which a prescription is addressed to the facility that wrote it, which is what lets the dispense add the medicine to the
// visit bill (the visit and the pharmacy are one facility).
const ownPharmacy = `f.kind = 'clinic' AND f.clinic_class IN ('pratama', 'utama')`

// Pharmacy returns a pharmacy the facility may send to: a pharmacy facility that opted in to receive prescriptions, or
// the facility itself when it is a clinic with its own pharmacy. ErrPharmacyNotFound otherwise.
func (s *Postgres) Pharmacy(ctx context.Context, facilityID, pharmacyID string) (domain.Pharmacy, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(pharmacyID) {
		return domain.Pharmacy{}, domain.ErrPharmacyNotFound
	}
	var ph domain.Pharmacy
	err := s.pool.QueryRow(ctx, `
		SELECT f.id::text, f.name FROM facilities f
		LEFT JOIN facility_settings st ON st.facility_id = f.id
		WHERE f.id = $2 AND (
			(f.kind = 'pharmacy' AND COALESCE(st.accepts_prescriptions, false) AND f.id <> $1)
			OR (f.id = $1 AND `+ownPharmacy+`))`, facilityID, pharmacyID).Scan(&ph.ID, &ph.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Pharmacy{}, domain.ErrPharmacyNotFound
	}
	return ph, err
}

// Directory is the "Send to" list: the facility itself when it has its own pharmacy, then pharmacies owned by the same
// account as the facility (in house), then the others, by name. The first in-house entry is the default. Only pharmacies
// that opted in appear.
func (s *Postgres) Directory(ctx context.Context, facilityID string, q domain.PharmacyQuery) ([]domain.PharmacyListing, error) {
	if !uuidRe.MatchString(facilityID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, address, phone, in_house FROM (
			SELECT f.id::text AS id, f.name, f.address, COALESCE(f.phone, '') AS phone, true AS in_house, 0 AS own
			FROM facilities f
			WHERE f.id = $1 AND `+ownPharmacy+`
			UNION ALL
			SELECT f.id::text, f.name, f.address, COALESCE(f.phone, ''), COALESCE(f.created_by = c.created_by, false), 1
			FROM facilities f
			JOIN facility_settings st ON st.facility_id = f.id AND st.accepts_prescriptions
			JOIN facilities c ON c.id = $1
			WHERE f.kind = 'pharmacy' AND f.id <> $1
		) d
		WHERE $2::text = '' OR name ILIKE '%' || $2 || '%' ESCAPE '\'
		ORDER BY own, in_house DESC, name, id LIMIT $3`, facilityID, likeEscape(q.Q), q.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PharmacyListing
	for rows.Next() {
		var l domain.PharmacyListing
		var inHouse bool
		if err := rows.Scan(&l.ID, &l.Name, &l.Address, &l.Phone, &inHouse); err != nil {
			return nil, err
		}
		l.Kind = domain.PharmacyExternal
		if inHouse {
			l.Kind = domain.PharmacyInHouse
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 && out[0].Kind == domain.PharmacyInHouse {
		out[0].IsDefault = true
	}
	return out, nil
}

// --- the pharmacy's view ---

// pharmacyCols projects only what dispensing needs. There is no MRN, phone, address, NIK, diagnosis or note of the
// prescribing facility in it (acceptance test: store/pharmacy_test.go).
const pharmacyCols = `p.id::text, COALESCE(p.number, ''), p.status, pt.full_name, to_char(pt.birth_date, 'YYYY-MM-DD'), pt.sex, pt.allergies, pt.payment_type,
	p.weight_kg::float8, COALESCE(du.full_name, ''), rf.name, p.sent_at, COALESCE(vu.full_name, ''), p.verified_at, p.ready_at,
	COALESCE(p.pharmacy_note, ''), COALESCE(p.return_reason, ''), p.collected_at,
	CASE p.collected_by_kind WHEN 'other' THEN COALESCE(p.collector_name, '') WHEN 'patient_or_guardian' THEN pt.full_name ELSE '' END,
	p.patient_id::text, p.facility_id::text, p.doctor_user_id::text, COALESCE(p.appointment_id::text, '')`

const pharmacyFrom = `
	FROM prescriptions p
	JOIN patients pt ON pt.id = p.patient_id AND pt.facility_id = p.facility_id
	JOIN facilities rf ON rf.id = p.facility_id
	LEFT JOIN users du ON du.id = p.doctor_user_id
	LEFT JOIN users vu ON vu.id = p.verified_by`

func scanPharmacyRx(row pgx.Row) (domain.PharmacyRx, error) {
	var r domain.PharmacyRx
	var sent *time.Time
	err := row.Scan(&r.ID, &r.Number, &r.Status, &r.Patient.FullName, &r.Patient.BirthDate, &r.Patient.Sex, &r.Patient.Allergies, &r.Patient.PaymentType,
		&r.WeightKg, &r.PrescriberName, &r.PrescriberFacility, &sent, &r.VerifiedByName, &r.VerifiedAt, &r.ReadyAt,
		&r.PharmacyNote, &r.ReturnReason, &r.CollectedAt, &r.CollectedByName, &r.PatientID, &r.PrescriberFacilityID, &r.PrescriberID, &r.VisitID)
	if err != nil {
		return r, err
	}
	if sent != nil {
		r.SentAt = sent.UTC()
	}
	utc(&r.VerifiedAt)
	utc(&r.ReadyAt)
	utc(&r.CollectedAt)
	if r.Patient.Allergies == nil {
		r.Patient.Allergies = []string{}
	}
	return r, nil
}

// pharmacyItems loads the lines of prescriptions the caller already proved to be addressed to its pharmacy.
func pharmacyItems(ctx context.Context, q queryer, ids []string) (map[string][]domain.Item, error) {
	out := map[string][]domain.Item{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT prescription_id::text, `+itemCols+` FROM prescription_items WHERE prescription_id = ANY($1::uuid[]) ORDER BY prescription_id, position`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rxID string
		var it domain.Item
		var perDay *int
		var raw []byte
		if err := rows.Scan(&rxID, &it.ID, &it.MedicineCode, &it.Name, &it.Strength, &it.Dose, &it.Frequency, &perDay, &it.Duration, &it.Quantity,
			&it.QuantityCount, &it.Instructions, &raw); err != nil {
			return nil, err
		}
		it.DosesPerDay = perDay
		if raw != nil {
			it2, err := scanItemCompound(it, raw)
			if err != nil {
				return nil, err
			}
			it = it2
		}
		out[rxID] = append(out[rxID], it)
	}
	return out, rows.Err()
}

// PharmacyList returns the queue of one pharmacy and its counts.
func (s *Postgres) PharmacyList(ctx context.Context, f domain.PharmacyFilter) ([]domain.PharmacyRx, domain.PharmacyCounts, error) {
	var counts domain.PharmacyCounts
	if !uuidRe.MatchString(f.PharmacyID) {
		return nil, counts, nil
	}
	var cursorAt *time.Time
	cursorID := "00000000-0000-0000-0000-000000000000"
	if f.Cursor != nil {
		at := f.Cursor.At.UTC()
		cursorAt, cursorID = &at, f.Cursor.ID
	}
	statuses := f.Statuses
	if statuses == nil {
		statuses = []string{}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+pharmacyCols+pharmacyFrom+`
		JOIN facilities ph ON ph.id = p.pharmacy_facility_id
		WHERE p.pharmacy_facility_id = $1
		  AND p.status = ANY($2)
		  AND ($3::text = '' OR pt.full_name ILIKE '%' || $3 || '%' ESCAPE '\' OR p.number ILIKE '%' || $3 || '%' ESCAPE '\')
		  AND ($4::text = '' OR p.sent_at >= ($4::date)::timestamp AT TIME ZONE ph.timezone)
		  AND ($5::text = '' OR p.sent_at < (($5::date) + 1)::timestamp AT TIME ZONE ph.timezone)
		  AND ($6::timestamptz IS NULL OR (p.sent_at, p.id) < ($6, $7::uuid))
		ORDER BY p.sent_at DESC, p.id DESC LIMIT $8`,
		f.PharmacyID, statuses, likeEscape(f.Q), f.From, f.To, cursorAt, cursorID, f.Limit+1)
	if err != nil {
		return nil, counts, err
	}
	defer rows.Close()
	var out []domain.PharmacyRx
	var ids []string
	for rows.Next() {
		r, err := scanPharmacyRx(rows)
		if err != nil {
			return nil, counts, err
		}
		out = append(out, r)
		ids = append(ids, r.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, counts, err
	}
	rows.Close()
	items, err := pharmacyItems(ctx, s.pool, ids)
	if err != nil {
		return nil, counts, err
	}
	for i := range out {
		out[i].Items = items[out[i].ID]
		if out[i].Items == nil {
			out[i].Items = []domain.Item{}
		}
	}
	err = s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE p.status = 'sent_to_pharmacy'), count(*) FILTER (WHERE p.status = 'preparing'),
		       count(*) FILTER (WHERE p.status = 'ready_for_pickup'),
		       count(*) FILTER (WHERE p.status = 'collected' AND (p.collected_at AT TIME ZONE f.timezone)::date = ($2::timestamptz AT TIME ZONE f.timezone)::date)
		FROM prescriptions p JOIN facilities f ON f.id = p.pharmacy_facility_id
		WHERE p.pharmacy_facility_id = $1`, f.PharmacyID, f.Now.UTC()).
		Scan(&counts.SentToPharmacy, &counts.Preparing, &counts.ReadyForPickup, &counts.CollectedToday)
	return out, counts, err
}

// PharmacyGet returns one prescription addressed to the pharmacy, with its lines and status history.
func (s *Postgres) PharmacyGet(ctx context.Context, pharmacyID, id string) (domain.PharmacyRx, error) {
	if !uuidRe.MatchString(pharmacyID) || !uuidRe.MatchString(id) {
		return domain.PharmacyRx{}, domain.ErrNotFound
	}
	return pharmacyGet(ctx, s.pool, pharmacyID, id)
}

func pharmacyGet(ctx context.Context, q queryer, pharmacyID, id string) (domain.PharmacyRx, error) {
	r, err := scanPharmacyRx(q.QueryRow(ctx, `SELECT `+pharmacyCols+pharmacyFrom+` WHERE p.pharmacy_facility_id = $1 AND p.id = $2`, pharmacyID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PharmacyRx{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	items, err := pharmacyItems(ctx, q, []string{id})
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	r.Items = items[id]
	if r.Items == nil {
		r.Items = []domain.Item{}
	}
	rows, err := q.Query(ctx, `SELECT status, at FROM prescription_events WHERE prescription_id = $1 ORDER BY id`, id)
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	defer rows.Close()
	r.History = []domain.StatusEvent{}
	for rows.Next() {
		var e domain.StatusEvent
		if err := rows.Scan(&e.Status, &e.At); err != nil {
			return domain.PharmacyRx{}, err
		}
		e.At = e.At.UTC()
		r.History = append(r.History, e)
	}
	return r, rows.Err()
}

// PharmacyTransition applies one pharmacy action. The row is locked FOR UPDATE, so two pharmacists acting at once are
// serialized: the second finds the new status and gets *InvalidTransitionError. The Dispense hook runs under that lock;
// when it fails nothing is written.
func (s *Postgres) PharmacyTransition(ctx context.Context, pharmacyID, id string, in domain.TransitionInput) (domain.PharmacyRx, error) {
	if !uuidRe.MatchString(pharmacyID) || !uuidRe.MatchString(id) {
		return domain.PharmacyRx{}, domain.ErrNotFound
	}
	if err := s.transitionTx(ctx, pharmacyID, id, in); err != nil {
		return domain.PharmacyRx{}, err
	}
	return s.PharmacyGet(ctx, pharmacyID, id) // after the transaction: it uses the pool
}

func (s *Postgres) transitionTx(ctx context.Context, pharmacyID, id string, in domain.TransitionInput) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM prescriptions WHERE pharmacy_facility_id = $1 AND id = $2 FOR UPDATE`, pharmacyID, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	if err != nil {
		return err
	}
	if !domain.CanTransition(status, in.To) {
		return &domain.InvalidTransitionError{From: status, To: in.To}
	}
	if in.Dispense != nil || in.Guard != nil {
		view, err := pharmacyGet(ctx, tx, pharmacyID, id)
		if err != nil {
			return err
		}
		ctx = db.WithTx(ctx, tx)
		if in.Guard != nil {
			if err := in.Guard(ctx, view); err != nil {
				return err
			}
		}
		if in.Dispense != nil {
			if err := in.Dispense(ctx, view); err != nil {
				return err // the hook's own error: nothing is written
			}
		}
	}
	at := in.At.UTC()
	var kind, collector any
	if in.Collection != nil {
		kind = in.Collection.Kind
		if in.Collection.Kind == domain.CollectedByOther {
			collector = in.Collection.CollectorName
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE prescriptions SET status = $3, updated_at = $4,
		       verified_by       = CASE WHEN $3 = 'preparing' THEN $5::uuid ELSE verified_by END,
		       verified_at       = CASE WHEN $3 = 'preparing' THEN $4::timestamptz ELSE verified_at END,
		       ready_at          = CASE WHEN $3 = 'ready_for_pickup' THEN $4::timestamptz ELSE ready_at END,
		       return_reason     = CASE WHEN $3 = 'returned_to_doctor' THEN $6::text ELSE return_reason END,
		       pharmacy_note     = COALESCE(NULLIF($7::text, ''), pharmacy_note),
		       collected_at      = CASE WHEN $3 = 'collected' THEN $4::timestamptz ELSE collected_at END,
		       collected_by_kind = CASE WHEN $3 = 'collected' THEN $8::text ELSE collected_by_kind END,
		       collector_name    = CASE WHEN $3 = 'collected' THEN $9::text ELSE collector_name END,
		       dispensed_by      = CASE WHEN $3 = 'collected' THEN $5::uuid ELSE dispensed_by END
		WHERE pharmacy_facility_id = $1 AND id = $2`,
		pharmacyID, id, in.To, at, in.ActorID, nullable(in.Reason), in.Note, kind, collector); err != nil {
		return err
	}
	// The step is recorded under the acting (pharmacy) facility.
	if _, err := tx.Exec(ctx, `INSERT INTO prescription_events (prescription_id, facility_id, status, at, actor_id) VALUES ($1, $2, $3, $4, $5)`,
		id, pharmacyID, in.To, at, in.ActorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Resend sends a returned prescription of the facility to a pharmacy again, keeping its number and history.
func (s *Postgres) Resend(ctx context.Context, facilityID, id string, in domain.ResendInput) error {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	status, updatedAt, err := lock(ctx, tx, facilityID, id)
	if err != nil {
		return err
	}
	if status != domain.StatusReturnedToDoctor {
		return &domain.InvalidTransitionError{From: status, To: domain.StatusSentToPharmacy}
	}
	if !updatedAt.Equal(in.ExpectedUpdatedAt.UTC()) {
		return domain.ErrChanged
	}
	issues := in.Safety
	if issues == nil {
		issues = []domain.SafetyIssue{}
	}
	snapshot, err := json.Marshal(issues)
	if err != nil {
		return err
	}
	at := in.At.UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE prescriptions SET status = 'sent_to_pharmacy', pharmacy_facility_id = $3, pharmacy_name = $4, sent_at = $5, updated_at = $5,
		       verified_by = NULL, verified_at = NULL, ready_at = NULL, return_reason = NULL, pharmacy_note = NULL, safety_snapshot = $6
		WHERE facility_id = $1 AND id = $2`, facilityID, id, in.Destination.PharmacyID, in.Destination.PharmacyName, at, snapshot); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO prescription_events (prescription_id, facility_id, status, at, actor_id) VALUES ($1, $2, 'sent_to_pharmacy', $3, $4)`,
		id, facilityID, at, in.ActorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
