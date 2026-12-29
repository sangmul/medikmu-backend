package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var (
	_ domain.SketchStore     = (*Postgres)(nil)
	_ domain.OdontogramStore = (*Postgres)(nil)
)

// --- sketches ---

type pinJSON struct {
	N     int     `json:"n"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Color string  `json:"color"`
	Title string  `json:"title"`
	Note  string  `json:"note"`
}

const sketchCols = `s.id::text, s.patient_id::text, COALESCE(s.appointment_id::text, ''), COALESCE(s.encounter_id::text, ''),
	s.template_id, s.title, s.file_id::text, s.width, s.height, s.pins, s.created_by::text, COALESCE(u.full_name, ''), s.created_at`

const sketchFrom = ` FROM sketches s JOIN users u ON u.id = s.created_by`

func scanSketch(row pgx.Row) (domain.Sketch, error) {
	var (
		sk  domain.Sketch
		raw []byte
	)
	err := row.Scan(&sk.ID, &sk.PatientID, &sk.VisitID, &sk.RecordID, &sk.TemplateID, &sk.Title, &sk.FileID, &sk.Width, &sk.Height,
		&raw, &sk.CreatedBy.ID, &sk.CreatedBy.FullName, &sk.CreatedAt)
	if err != nil {
		return domain.Sketch{}, err
	}
	var pins []pinJSON
	if err := json.Unmarshal(raw, &pins); err != nil {
		return domain.Sketch{}, fmt.Errorf("decode pins: %w", err)
	}
	sk.Pins = make([]domain.Pin, 0, len(pins))
	for _, p := range pins {
		sk.Pins = append(sk.Pins, domain.Pin{N: p.N, X: p.X, Y: p.Y, Color: p.Color, Title: p.Title, Note: p.Note})
	}
	sk.CreatedAt = sk.CreatedAt.UTC()
	return sk, nil
}

// CreateSketch inserts a sketch. The guards keep the row inside the facility, on the patient's own visit and on a
// draft record of the patient; the record row is locked FOR SHARE in the same statement, so a signature cannot slip in
// between the check and the insert. The saved row is read after the statement ended.
func (s *Postgres) CreateSketch(ctx context.Context, facilityID string, sk domain.Sketch, createdBy string, at time.Time) (domain.Sketch, error) {
	if !uuidRe.MatchString(sk.PatientID) || !uuidRe.MatchString(sk.FileID) || !uuidRe.MatchString(createdBy) {
		return domain.Sketch{}, domain.ErrNotFound
	}
	pins := make([]pinJSON, 0, len(sk.Pins))
	for _, p := range sk.Pins {
		pins = append(pins, pinJSON{N: p.N, X: p.X, Y: p.Y, Color: p.Color, Title: p.Title, Note: p.Note})
	}
	rawPins, err := json.Marshal(pins)
	if err != nil {
		return domain.Sketch{}, fmt.Errorf("encode pins: %w", err)
	}
	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO sketches (facility_id, patient_id, appointment_id, encounter_id, template_id, title, file_id, width, height, pins, created_by, created_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::text, $6::text, $7::uuid, $8::int, $9::int, $10::jsonb, $11::uuid, $12::timestamptz
		WHERE EXISTS (SELECT 1 FROM patients WHERE id = $2 AND facility_id = $1)
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM appointments WHERE id = $3 AND facility_id = $1 AND patient_id = $2))
		  AND ($4::uuid IS NULL OR EXISTS (SELECT 1 FROM encounters WHERE id = $4 AND facility_id = $1 AND patient_id = $2 AND status = 'draft' FOR SHARE))
		RETURNING id::text`,
		facilityID, sk.PatientID, nullUUID(sk.VisitID), nullUUID(sk.RecordID), sk.TemplateID, sk.Title, sk.FileID, sk.Width, sk.Height,
		rawPins, createdBy, at).Scan(&id)
	switch {
	case err == nil:
		return s.GetSketch(ctx, facilityID, id)
	case errors.Is(err, pgx.ErrNoRows):
		return domain.Sketch{}, s.whySketchRefused(ctx, facilityID, sk)
	case isFKViolation(err) || isUniqueViolation(err):
		return domain.Sketch{}, domain.ErrNotFound // an unknown file, or one that already belongs to a sketch
	}
	return domain.Sketch{}, fmt.Errorf("insert sketch: %w", err)
}

// whySketchRefused tells a signed record from every other refusal (not found, other facility or patient).
func (s *Postgres) whySketchRefused(ctx context.Context, facilityID string, sk domain.Sketch) error {
	if sk.RecordID == "" || !uuidRe.MatchString(sk.RecordID) {
		return domain.ErrNotFound
	}
	var status string
	err := s.pool.QueryRow(ctx, `SELECT status FROM encounters WHERE facility_id = $1 AND id = $2 AND patient_id = $3`,
		facilityID, sk.RecordID, sk.PatientID).Scan(&status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.ErrNotFound
	case err != nil:
		return fmt.Errorf("read record status: %w", err)
	case status == domain.RecordSigned:
		return domain.ErrRecordSigned
	}
	return domain.ErrNotFound
}

// DiscardSketch deletes a sketch that was never shown (its image could not be claimed).
func (s *Postgres) DiscardSketch(ctx context.Context, facilityID, id string) error {
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM sketches WHERE facility_id = $1 AND id = $2`, facilityID, id); err != nil {
		return fmt.Errorf("discard sketch: %w", err)
	}
	return nil
}

// GetSketch returns a sketch that is not removed.
func (s *Postgres) GetSketch(ctx context.Context, facilityID, id string) (domain.Sketch, error) {
	if !uuidRe.MatchString(id) {
		return domain.Sketch{}, domain.ErrNotFound
	}
	sk, err := scanSketch(s.pool.QueryRow(ctx, `SELECT `+sketchCols+sketchFrom+` WHERE s.facility_id = $1 AND s.id = $2 AND s.removed_at IS NULL`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Sketch{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Sketch{}, fmt.Errorf("get sketch: %w", err)
	}
	return sk, nil
}

// ListSketches returns up to Limit+1 sketches, newest first.
func (s *Postgres) ListSketches(ctx context.Context, facilityID, patientID string, f domain.SketchFilter) ([]domain.Sketch, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	var curAt *time.Time
	var curID *string
	if f.Cursor != nil {
		curAt, curID = &f.Cursor.At, &f.Cursor.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+sketchCols+sketchFrom+`
		WHERE s.facility_id = $1 AND s.patient_id = $2 AND s.removed_at IS NULL
		  AND ($3::uuid IS NULL OR s.appointment_id = $3)
		  AND ($4::uuid IS NULL OR s.encounter_id = $4)
		  AND ($5::text = '' OR s.template_id = $5)
		  AND ($6::timestamptz IS NULL OR (s.created_at, s.id) < ($6, $7::uuid))
		ORDER BY s.created_at DESC, s.id DESC LIMIT $8`,
		facilityID, patientID, nullUUID(f.VisitID), nullUUID(f.RecordID), f.TemplateID, curAt, curID, f.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("list sketches: %w", err)
	}
	defer rows.Close()
	var out []domain.Sketch
	for rows.Next() {
		sk, err := scanSketch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan sketch: %w", err)
		}
		out = append(out, sk)
	}
	return out, rows.Err()
}

// RemoveSketch marks a sketch removed; the row and the image stay.
func (s *Postgres) RemoveSketch(ctx context.Context, facilityID, id, actorID string, at time.Time) error {
	if !uuidRe.MatchString(id) || !uuidRe.MatchString(actorID) {
		return domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE sketches SET removed_at = $3, removed_by = $4 WHERE facility_id = $1 AND id = $2 AND removed_at IS NULL`,
		facilityID, id, at, actorID)
	if err != nil {
		return fmt.Errorf("remove sketch: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SketchIDsForVisit returns the ids of the visit's sketches that are not removed, oldest first.
func (s *Postgres) SketchIDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error) {
	if !uuidRe.MatchString(visitID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM sketches
		WHERE facility_id = $1 AND appointment_id = $2 AND removed_at IS NULL ORDER BY created_at, id`, facilityID, visitID)
	if err != nil {
		return nil, fmt.Errorf("list visit sketches: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan sketch id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == pgUniqueViolation
}

// --- odontogram ---

type toothJSON struct {
	Condition string `json:"condition"`
	Note      string `json:"note"`
}

func decodeTeeth(raw []byte) (map[string]domain.Tooth, error) {
	var m map[string]toothJSON
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode teeth: %w", err)
	}
	out := make(map[string]domain.Tooth, len(m))
	for id, t := range m {
		out[id] = domain.Tooth{Condition: t.Condition, Note: t.Note}
	}
	return out, nil
}

// CurrentOdontogram returns the highest revision, or revision 0 and no teeth.
func (s *Postgres) CurrentOdontogram(ctx context.Context, facilityID, patientID string) (domain.Odontogram, error) {
	o := domain.Odontogram{PatientID: patientID, Teeth: map[string]domain.Tooth{}}
	if !uuidRe.MatchString(patientID) {
		return o, nil
	}
	var (
		raw    []byte
		at     time.Time
		by     string
		byName string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT r.revision, r.teeth, r.saved_at, COALESCE(r.saved_by::text, ''), COALESCE(u.full_name, '')
		FROM odontogram_revisions r LEFT JOIN users u ON u.id = r.saved_by
		WHERE r.facility_id = $1 AND r.patient_id = $2 ORDER BY r.revision DESC LIMIT 1`, facilityID, patientID).Scan(&o.Revision, &raw, &at, &by, &byName)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, nil
	}
	if err != nil {
		return domain.Odontogram{}, fmt.Errorf("current odontogram: %w", err)
	}
	if o.Teeth, err = decodeTeeth(raw); err != nil {
		return domain.Odontogram{}, err
	}
	at = at.UTC()
	o.UpdatedAt = &at
	o.UpdatedBy = &domain.Person{ID: by, FullName: byName}
	return o, nil
}

// SaveOdontogram appends one revision in a single statement: it only inserts while BaseRevision is the highest one, and
// the unique (facility, patient, revision) constraint settles two simultaneous saves of the same base (the loser
// gets a conflict). No transaction, so nothing here can hold a connection while asking the pool for another.
func (s *Postgres) SaveOdontogram(ctx context.Context, facilityID string, in domain.OdontogramSave) (domain.Odontogram, error) {
	if !uuidRe.MatchString(in.PatientID) || (in.VisitID != "" && !uuidRe.MatchString(in.VisitID)) || !uuidRe.MatchString(in.ActorID) {
		return domain.Odontogram{}, domain.ErrNotFound
	}
	teeth := make(map[string]toothJSON, len(in.Teeth))
	for id, t := range in.Teeth {
		teeth[id] = toothJSON{Condition: t.Condition, Note: t.Note}
	}
	raw, err := json.Marshal(teeth)
	if err != nil {
		return domain.Odontogram{}, fmt.Errorf("encode teeth: %w", err)
	}
	changed := in.Changed
	if changed == nil {
		changed = []string{}
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO odontogram_revisions (facility_id, patient_id, revision, teeth, changed_teeth, visit_id, saved_by, saved_at)
		SELECT $1::uuid, $2::uuid, $3::int + 1, $4::jsonb, $5::text[], $6::uuid, $7::uuid, $8::timestamptz
		WHERE EXISTS (SELECT 1 FROM patients WHERE id = $2 AND facility_id = $1)
		  AND ($6::uuid IS NULL OR EXISTS (SELECT 1 FROM appointments WHERE id = $6 AND facility_id = $1 AND patient_id = $2))
		  AND COALESCE((SELECT max(revision) FROM odontogram_revisions WHERE facility_id = $1 AND patient_id = $2), 0) = $3::int`,
		facilityID, in.PatientID, in.BaseRevision, raw, changed, nullUUID(in.VisitID), in.ActorID, in.At)
	if err != nil && !isUniqueViolation(err) {
		return domain.Odontogram{}, fmt.Errorf("insert odontogram revision: %w", err)
	}
	if err == nil && tag.RowsAffected() == 1 {
		return s.CurrentOdontogram(ctx, facilityID, in.PatientID)
	}
	// Refused: the chart moved on (a conflict), or the patient or visit does not exist in this facility.
	var known bool
	if perr := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM patients WHERE id = $1 AND facility_id = $2)`, in.PatientID, facilityID).Scan(&known); perr != nil {
		return domain.Odontogram{}, fmt.Errorf("check patient: %w", perr)
	}
	if !known {
		return domain.Odontogram{}, domain.ErrNotFound
	}
	cur, cerr := s.CurrentOdontogram(ctx, facilityID, in.PatientID)
	if cerr != nil {
		return domain.Odontogram{}, cerr
	}
	if cur.Revision != in.BaseRevision {
		return domain.Odontogram{}, &domain.RevisionConflictError{Current: cur.Revision}
	}
	if err != nil { // unique violation although the base is current: a save that committed between the two statements
		return domain.Odontogram{}, &domain.RevisionConflictError{Current: cur.Revision + 1}
	}
	return domain.Odontogram{}, domain.ErrNotFound
}

// ListOdontogramRevisions returns up to limit+1 revisions, newest first, after the cursor's row.
func (s *Postgres) ListOdontogramRevisions(ctx context.Context, facilityID, patientID string, cursor *domain.Cursor, limit int) ([]domain.OdontogramRevision, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	var curID *string
	if cursor != nil {
		curID = &cursor.ID
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.id::text, r.revision, r.saved_at, COALESCE(r.saved_by::text, ''), COALESCE(u.full_name, ''),
		       COALESCE(r.visit_id::text, ''), r.changed_teeth
		FROM odontogram_revisions r LEFT JOIN users u ON u.id = r.saved_by
		WHERE r.facility_id = $1 AND r.patient_id = $2
		  AND ($3::uuid IS NULL OR r.revision < (SELECT revision FROM odontogram_revisions WHERE id = $3 AND facility_id = $1 AND patient_id = $2))
		ORDER BY r.revision DESC LIMIT $4`, facilityID, patientID, curID, limit+1)
	if err != nil {
		return nil, fmt.Errorf("list odontogram revisions: %w", err)
	}
	defer rows.Close()
	var out []domain.OdontogramRevision
	for rows.Next() {
		var r domain.OdontogramRevision
		if err := rows.Scan(&r.ID, &r.Revision, &r.SavedAt, &r.SavedBy.ID, &r.SavedBy.FullName, &r.VisitID, &r.ChangedTeeth); err != nil {
			return nil, fmt.Errorf("scan odontogram revision: %w", err)
		}
		r.SavedAt = r.SavedAt.UTC()
		if r.ChangedTeeth == nil {
			r.ChangedTeeth = []string{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
