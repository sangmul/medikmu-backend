package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var _ domain.NotesStore = (*Postgres)(nil)

// --- notes (encounters) ---

const recordCols = `e.id::text, e.patient_id::text, COALESCE(e.appointment_id::text, ''), e.specialty, e.status, e.sections,
	e.version, e.signed_at, COALESCE(e.signed_by::text, ''), COALESCE(sb.full_name, ''), e.doctor_user_id::text,
	COALESCE(d.full_name, ''), e.created_at, e.updated_at`

const recordFrom = ` FROM encounters e
	JOIN users d ON d.id = e.doctor_user_id
	LEFT JOIN users sb ON sb.id = e.signed_by`

func scanRecord(row pgx.Row) (domain.Record, error) {
	var (
		r        domain.Record
		raw      []byte
		signedBy string
		signer   string
	)
	err := row.Scan(&r.ID, &r.PatientID, &r.VisitID, &r.Specialty, &r.Status, &raw, &r.Version, &r.SignedAt, &signedBy, &signer,
		&r.Doctor.ID, &r.Doctor.FullName, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return domain.Record{}, err
	}
	if err := json.Unmarshal(raw, &r.Sections); err != nil {
		return domain.Record{}, fmt.Errorf("decode sections: %w", err)
	}
	if r.Sections == nil {
		r.Sections = map[string]string{}
	}
	r.CreatedAt, r.UpdatedAt = r.CreatedAt.UTC(), r.UpdatedAt.UTC()
	if r.SignedAt != nil {
		t := r.SignedAt.UTC()
		r.SignedAt = &t
		r.SignedBy = &domain.Person{ID: signedBy, FullName: signer}
	}
	r.Addenda = []domain.Addendum{}
	return r, nil
}

// CreateRecord inserts a draft. The guards keep the row inside the facility and on the visit's own patient; a second
// record for a visit loses the ON CONFLICT race and is reported with the id of the winner.
func (s *Postgres) CreateRecord(ctx context.Context, facilityID string, in domain.NoteInput, at time.Time) (domain.Record, error) {
	if !uuidRe.MatchString(in.PatientID) || (in.VisitID != "" && !uuidRe.MatchString(in.VisitID)) {
		return domain.Record{}, domain.ErrNotFound
	}
	sections, err := marshalSections(in.Sections)
	if err != nil {
		return domain.Record{}, err
	}
	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO encounters (facility_id, patient_id, appointment_id, doctor_user_id, specialty, sections, created_at, updated_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::text, $6::jsonb, $7::timestamptz, $7::timestamptz
		WHERE EXISTS (SELECT 1 FROM patients WHERE id = $2 AND facility_id = $1)
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM appointments WHERE id = $3 AND facility_id = $1 AND patient_id = $2))
		ON CONFLICT (appointment_id) DO NOTHING
		RETURNING id::text`,
		facilityID, in.PatientID, nullUUID(in.VisitID), in.DoctorID, in.Specialty, sections, at).Scan(&id)
	switch {
	case err == nil:
		return s.GetRecord(ctx, facilityID, id)
	case !errors.Is(err, pgx.ErrNoRows):
		if isFKViolation(err) {
			return domain.Record{}, domain.ErrNotFound
		}
		return domain.Record{}, fmt.Errorf("insert record: %w", err)
	}
	if in.VisitID != "" {
		var existing string
		err := s.pool.QueryRow(ctx, `SELECT id::text FROM encounters WHERE facility_id = $1 AND appointment_id = $2`, facilityID, in.VisitID).Scan(&existing)
		if err == nil {
			return domain.Record{}, &domain.RecordExistsError{RecordID: existing}
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return domain.Record{}, fmt.Errorf("find existing record: %w", err)
		}
	}
	return domain.Record{}, domain.ErrNotFound
}

// GetRecord returns a record with its addenda.
func (s *Postgres) GetRecord(ctx context.Context, facilityID, id string) (domain.Record, error) {
	if !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrNotFound
	}
	r, err := scanRecord(s.pool.QueryRow(ctx, `SELECT `+recordCols+recordFrom+` WHERE e.facility_id = $1 AND e.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Record{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Record{}, fmt.Errorf("get record: %w", err)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.id::text, a.text, COALESCE(a.added_by::text, ''), COALESCE(u.full_name, ''), a.created_at
		FROM encounter_addenda a LEFT JOIN users u ON u.id = a.added_by
		WHERE a.facility_id = $1 AND a.encounter_id = $2 ORDER BY a.created_at, a.id`, facilityID, id)
	if err != nil {
		return domain.Record{}, fmt.Errorf("list addenda: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a domain.Addendum
		if err := rows.Scan(&a.ID, &a.Text, &a.AddedBy.ID, &a.AddedBy.FullName, &a.CreatedAt); err != nil {
			return domain.Record{}, fmt.Errorf("scan addendum: %w", err)
		}
		a.CreatedAt = a.CreatedAt.UTC()
		r.Addenda = append(r.Addenda, a)
	}
	return r, rows.Err()
}

// PatchRecord merges the sections of a draft under the version lock. The update and the revision row share one
// transaction that only uses its own connection; the saved record is read after it ended.
func (s *Postgres) PatchRecord(ctx context.Context, facilityID, id string, version int, set map[string]string, clear []string, actorID string, at time.Time) (domain.Record, error) {
	if !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrNotFound
	}
	patch, err := marshalSections(set)
	if err != nil {
		return domain.Record{}, err
	}
	if clear == nil {
		clear = []string{}
	}
	ok, err := s.writeVersion(ctx, facilityID, id, actorID, at, `
		UPDATE encounters SET sections = (sections || $4::jsonb) - $5::text[], version = version + 1, updated_at = $6
		WHERE facility_id = $1 AND id = $2 AND version = $3 AND status = 'draft'
		RETURNING version, sections`, func(v int) bool { return v%domain.RevisionEvery == 0 },
		facilityID, id, version, patch, clear, at)
	if err != nil {
		return domain.Record{}, err
	}
	if !ok {
		return domain.Record{}, s.whyNotWritten(ctx, facilityID, id)
	}
	return s.GetRecord(ctx, facilityID, id)
}

// SignRecord signs a draft under the version lock and keeps the signed state as a revision, in one transaction.
func (s *Postgres) SignRecord(ctx context.Context, facilityID, id string, version int, actorID string, at time.Time) (domain.Record, error) {
	if !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrNotFound
	}
	ok, err := s.writeVersion(ctx, facilityID, id, actorID, at, `
		UPDATE encounters SET status = 'signed', signed_at = $4, signed_by = $5, version = version + 1, updated_at = $4
		WHERE facility_id = $1 AND id = $2 AND version = $3 AND status = 'draft'
		RETURNING version, sections`, func(int) bool { return true },
		facilityID, id, version, at, actorID)
	if err != nil {
		return domain.Record{}, err
	}
	if !ok {
		return domain.Record{}, s.whyNotWritten(ctx, facilityID, id)
	}
	return s.GetRecord(ctx, facilityID, id)
}

// writeVersion runs update (which must RETURNING version, sections) and, when keep(newVersion) says so, copies the
// result to encounter_revisions in the same transaction. ok is false when the update matched no row.
func (s *Postgres) writeVersion(ctx context.Context, facilityID, id, actorID string, at time.Time, update string, keep func(int) bool, args ...any) (ok bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var (
		version  int
		sections []byte
	)
	err = tx.QueryRow(ctx, update, args...).Scan(&version, &sections)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("update record: %w", err)
	}
	if keep(version) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO encounter_revisions (facility_id, encounter_id, version, sections, saved_at, saved_by)
			VALUES ($1, $2, $3, $4::jsonb, $5, $6)`, facilityID, id, version, sections, at, nullUUID(actorID)); err != nil {
			return false, fmt.Errorf("insert revision: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// whyNotWritten explains a guarded update that matched nothing: no such record, already signed, or a stale version.
func (s *Postgres) whyNotWritten(ctx context.Context, facilityID, id string) error {
	var (
		status  string
		version int
	)
	err := s.pool.QueryRow(ctx, `SELECT status, version FROM encounters WHERE facility_id = $1 AND id = $2`, facilityID, id).Scan(&status, &version)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.ErrNotFound
	case err != nil:
		return fmt.Errorf("read record state: %w", err)
	case status == domain.RecordSigned:
		return domain.ErrRecordSigned
	}
	return &domain.VersionConflictError{Current: version}
}

// AddAddendum appends to a signed record.
func (s *Postgres) AddAddendum(ctx context.Context, facilityID, id, text, actorID string, at time.Time) (domain.Addendum, error) {
	if !uuidRe.MatchString(id) {
		return domain.Addendum{}, domain.ErrNotFound
	}
	var a domain.Addendum
	err := s.pool.QueryRow(ctx, `
		WITH ins AS (
			INSERT INTO encounter_addenda (facility_id, encounter_id, text, added_by, created_at)
			SELECT $1::uuid, $2::uuid, $3::text, $4::uuid, $5::timestamptz
			WHERE EXISTS (SELECT 1 FROM encounters WHERE id = $2 AND facility_id = $1 AND status = 'signed')
			RETURNING id, text, added_by, created_at)
		SELECT ins.id::text, ins.text, COALESCE(ins.added_by::text, ''), COALESCE(u.full_name, ''), ins.created_at
		FROM ins LEFT JOIN users u ON u.id = ins.added_by`, facilityID, id, text, nullUUID(actorID), at).
		Scan(&a.ID, &a.Text, &a.AddedBy.ID, &a.AddedBy.FullName, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		var one int
		if err := s.pool.QueryRow(ctx, `SELECT 1 FROM encounters WHERE facility_id = $1 AND id = $2`, facilityID, id).Scan(&one); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.Addendum{}, domain.ErrNotFound
			}
			return domain.Addendum{}, fmt.Errorf("find record: %w", err)
		}
		return domain.Addendum{}, domain.ErrRecordNotSigned
	}
	if err != nil {
		return domain.Addendum{}, fmt.Errorf("insert addendum: %w", err)
	}
	a.CreatedAt = a.CreatedAt.UTC()
	return a, nil
}

// recordDay is the facility-local day of the visit (of the note when it has no visit).
const recordDay = `to_char(COALESCE(a.starts_at, e.created_at) AT TIME ZONE f.timezone, '` + dateFmt + `')`

// ListRecords returns up to f.Limit+1 summaries newest first. The primary diagnosis is a join (at most one per visit
// by the partial unique index), so the page costs one query.
func (s *Postgres) ListRecords(ctx context.Context, facilityID, patientID string, f domain.RecordFilter) ([]domain.RecordSummary, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	chief := make([]string, len(domain.ChiefKeys))
	for i, k := range domain.ChiefKeys {
		chief[i] = "e.sections->>'" + k + "'" // keys come from the constant allow-list, never from input
	}
	q := `SELECT e.id::text, COALESCE(e.appointment_id::text, ''), ` + recordDay + `, e.specialty, e.status,
		left(COALESCE(` + strings.Join(chief, ", ") + `, ''), 500), e.doctor_user_id::text, COALESCE(u.full_name, ''),
		COALESCE(pd.code, ''), COALESCE(pd.title, ''), pd.id IS NOT NULL, e.created_at
		FROM encounters e
		JOIN facilities f ON f.id = e.facility_id
		JOIN users u ON u.id = e.doctor_user_id
		LEFT JOIN appointments a ON a.id = e.appointment_id AND a.facility_id = e.facility_id
		LEFT JOIN diagnoses pd ON pd.facility_id = e.facility_id AND pd.appointment_id = e.appointment_id
			AND pd.kind = 'primary' AND pd.removed_at IS NULL
		WHERE e.facility_id = $1 AND e.patient_id = $2`
	args := []any{facilityID, patientID}
	add := func(cond string, v any) {
		args = append(args, v)
		q += fmt.Sprintf(" AND "+cond, len(args))
	}
	if f.From != "" {
		add(recordDay+" >= $%d", f.From)
	}
	if f.To != "" {
		add(recordDay+" <= $%d", f.To)
	}
	if f.Status != "" {
		add("e.status = $%d", f.Status)
	}
	if f.Cursor != nil {
		args = append(args, f.Cursor.At, f.Cursor.ID)
		q += fmt.Sprintf(" AND (e.created_at, e.id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	args = append(args, f.Limit+1)
	q += fmt.Sprintf(" ORDER BY e.created_at DESC, e.id DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list records: %w", err)
	}
	defer rows.Close()
	var out []domain.RecordSummary
	for rows.Next() {
		var (
			r      domain.RecordSummary
			dx     domain.DiagnosisRef
			hasDx  bool
			docID  string
			docNam string
		)
		if err := rows.Scan(&r.ID, &r.VisitID, &r.Date, &r.Specialty, &r.Status, &r.Chief, &docID, &docNam, &dx.Code, &dx.Title, &hasDx, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan record: %w", err)
		}
		r.Doctor = domain.Person{ID: docID, FullName: docNam}
		r.CreatedAt = r.CreatedAt.UTC()
		if hasDx {
			r.PrimaryDiagnosis = &dx
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountDrafts counts the doctor's unsigned records and those created before the facility-local day of now.
func (s *Postgres) CountDrafts(ctx context.Context, facilityID, doctorID string, now time.Time) (domain.DraftCount, error) {
	var c domain.DraftCount
	if !uuidRe.MatchString(doctorID) {
		return c, nil
	}
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)::int,
		       count(*) FILTER (WHERE (e.created_at AT TIME ZONE f.timezone)::date < ($3::timestamptz AT TIME ZONE f.timezone)::date)::int
		FROM encounters e JOIN facilities f ON f.id = e.facility_id
		WHERE e.facility_id = $1 AND e.doctor_user_id = $2 AND e.status = 'draft'`, facilityID, doctorID, now).Scan(&c.Drafts, &c.OlderThanToday)
	if err != nil {
		return domain.DraftCount{}, fmt.Errorf("count drafts: %w", err)
	}
	return c, nil
}

// ClaimUpdateAudit lets one caller per record per minute write the autosave audit row.
func (s *Postgres) ClaimUpdateAudit(ctx context.Context, facilityID, id string, at time.Time) (bool, error) {
	if !uuidRe.MatchString(id) {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE encounters SET last_audit_at = $3::timestamptz
		WHERE facility_id = $1 AND id = $2 AND status = 'draft'
		  AND (last_audit_at IS NULL OR last_audit_at <= $3::timestamptz - interval '1 minute')`, facilityID, id, at)
	if err != nil {
		return false, fmt.Errorf("claim audit: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// marshalSections encodes a section map as a JSON object (a nil map is {}, never null).
func marshalSections(m map[string]string) ([]byte, error) {
	if m == nil {
		m = map[string]string{}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode sections: %w", err)
	}
	return b, nil
}
