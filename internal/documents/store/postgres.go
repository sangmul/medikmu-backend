// Package store persists documents. Every query filters by facility_id; the verification lookup of #43 is the one that has no
// facility and it reads only what the public answer needs.
package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
)

// Postgres implements domain.Store.
type Postgres struct {
	pool    *pgxpool.Pool
	newCode func() string
}

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool, newCode: RandomCode} }

// WithCodeGenerator replaces the verification code generator (tests force collisions).
func (s *Postgres) WithCodeGenerator(f func() string) *Postgres { s.newCode = f; return s }

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// RandomCode returns 8 random Crockford base32 characters (40 bits) grouped 4-4, like K7QX-4M2R.
func RandomCode() string {
	var b [domain.CodeLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	out := make([]byte, 0, domain.CodeLen+1)
	for i, x := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, crockford[int(x)%32])
	}
	return string(out)
}

const cols = `d.id::text, d.facility_id::text, d.type, d.status, COALESCE(d.number, ''), COALESCE(d.verification_code, ''), d.patient_id::text, d.patient_snapshot,
	COALESCE(d.visit_id::text, ''), d.content, COALESCE(d.created_by::text, ''), d.created_by_name, d.created_at, COALESCE(d.issued_by::text, ''), d.issued_at,
	COALESCE(d.signed_by_name, ''), d.signer_credentials, COALESCE(d.voided_by::text, ''), COALESCE(vu.full_name, ''), d.voided_at, COALESCE(d.void_reason, ''),
	COALESCE(d.supersedes::text, ''), d.billing, COALESCE(d.appointment_id::text, '')`

const from = ` FROM documents d LEFT JOIN users vu ON vu.id = d.voided_by`

func scan(r pgx.Row) (domain.Document, error) {
	var d domain.Document
	var snap, creds, billing []byte
	err := r.Scan(&d.ID, &d.FacilityID, &d.Type, &d.Status, &d.Number, &d.Code, &d.PatientID, &snap, &d.VisitID, &d.Content, &d.CreatedBy.ID, &d.CreatedBy.Name, &d.CreatedAt,
		&d.IssuedBy.ID, &d.IssuedAt, &d.SignedBy, &creds, &d.VoidedBy.ID, &d.VoidedBy.Name, &d.VoidedAt, &d.VoidReason, &d.Supersedes, &billing, &d.Appointment)
	if err != nil {
		return domain.Document{}, err
	}
	if err := json.Unmarshal(snap, &d.Patient); err != nil {
		return domain.Document{}, fmt.Errorf("patient snapshot: %w", err)
	}
	if len(creds) > 0 {
		d.Credentials = &domain.Credentials{}
		if err := json.Unmarshal(creds, d.Credentials); err != nil {
			return domain.Document{}, fmt.Errorf("signer credentials: %w", err)
		}
	}
	if len(billing) > 0 {
		d.Billing = &domain.Billing{}
		if err := json.Unmarshal(billing, d.Billing); err != nil {
			return domain.Document{}, fmt.Errorf("billing result: %w", err)
		}
	}
	d.IssuedBy.Name = d.SignedBy
	return d, nil
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func get(ctx context.Context, q queryer, facilityID, id string, lock bool) (domain.Document, error) {
	sql := `SELECT ` + cols + from + ` WHERE d.id::text = $1 AND d.facility_id = $2::uuid`
	if lock {
		sql += ` FOR UPDATE OF d`
	}
	d, err := scan(q.QueryRow(ctx, sql, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Document{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Document{}, fmt.Errorf("get document: %w", err)
	}
	return d, nil
}

// Get returns a document.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Document, error) {
	return get(ctx, s.pool, facilityID, id, false)
}

// Create inserts a draft.
func (s *Postgres) Create(ctx context.Context, d domain.Document) (domain.Document, error) {
	snap, err := json.Marshal(d.Patient)
	if err != nil {
		return domain.Document{}, fmt.Errorf("marshal snapshot: %w", err)
	}
	var id string
	err = s.pool.QueryRow(ctx, `INSERT INTO documents (facility_id, type, patient_id, patient_snapshot, visit_id, content, created_by, created_by_name, supersedes)
		VALUES ($1::uuid, $2, $3::uuid, $4::jsonb, NULLIF($5, '')::uuid, $6::jsonb, NULLIF($7, '')::uuid, $8, NULLIF($9, '')::uuid) RETURNING id::text`,
		d.FacilityID, d.Type, d.PatientID, snap, d.VisitID, d.Content, d.CreatedBy.ID, d.CreatedBy.Name, d.Supersedes).Scan(&id)
	if err != nil {
		return domain.Document{}, fmt.Errorf("insert document: %w", err)
	}
	return s.Get(ctx, d.FacilityID, id)
}

// UpdateContent replaces a draft's content.
func (s *Postgres) UpdateContent(ctx context.Context, facilityID, id string, content []byte) (domain.Document, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Document{}, fmt.Errorf("update document: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := get(ctx, tx, facilityID, id, true)
	if err != nil {
		return domain.Document{}, err
	}
	if d.Status != domain.StatusDraft {
		return domain.Document{}, domain.ErrLocked
	}
	if _, err := tx.Exec(ctx, `UPDATE documents SET content = $3::jsonb WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, content); err != nil {
		return domain.Document{}, fmt.Errorf("update document: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Document{}, fmt.Errorf("update document: %w", err)
	}
	return s.Get(ctx, facilityID, id)
}

// DeleteDraft removes a draft; issued and void documents are never deleted.
func (s *Postgres) DeleteDraft(ctx context.Context, facilityID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM documents WHERE id::text = $1 AND facility_id = $2::uuid AND status = 'draft'`, id, facilityID)
	if err != nil {
		return fmt.Errorf("delete document: %w", err)
	}
	if tag.RowsAffected() == 0 {
		d, err := s.Get(ctx, facilityID, id)
		if err != nil {
			return err
		}
		if d.Status != domain.StatusDraft {
			return domain.ErrLocked
		}
		return domain.ErrNotFound
	}
	return nil
}

var months = [...]string{"I", "II", "III", "IV", "V", "VI", "VII", "VIII", "IX", "X", "XI", "XII"}

// Number formats PREFIX/NNN/ROMAN/YYYY.
func Number(docType string, seq int64, month time.Month, year int) string {
	return fmt.Sprintf("%s/%03d/%s/%d", domain.Prefixes[docType], seq, months[month-1], year)
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// Issue locks the draft, takes the next number of (facility, type, year) from a row-locked counter, gives the letter a random
// verification code (retrying on a collision) and, when it replaces a document, voids that one: one transaction, so a failure
// leaves neither a used number nor a half-replaced letter.
func (s *Postgres) Issue(ctx context.Context, facilityID, id string, in domain.IssueData) (domain.Document, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Document{}, fmt.Errorf("issue document: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := get(ctx, tx, facilityID, id, true)
	if err != nil {
		return domain.Document{}, err
	}
	if d.Status != domain.StatusDraft {
		return domain.Document{}, domain.ErrNotDraft
	}
	local := in.Now.In(in.Zone)
	var seq int64
	if err := tx.QueryRow(ctx, `INSERT INTO document_counters (facility_id, type, year, last_seq) VALUES ($1::uuid, $2, $3, 1)
		ON CONFLICT (facility_id, type, year) DO UPDATE SET last_seq = document_counters.last_seq + 1 RETURNING last_seq`, facilityID, d.Type, local.Year()).Scan(&seq); err != nil {
		return domain.Document{}, fmt.Errorf("document counter: %w", err)
	}
	if d.Supersedes != "" {
		old, err := get(ctx, tx, facilityID, d.Supersedes, true)
		if err != nil || old.Status != domain.StatusIssued {
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return domain.Document{}, err
			}
			return domain.Document{}, domain.ErrSupersededClosed
		}
		if _, err := tx.Exec(ctx, `UPDATE documents SET status = 'void', voided_by = $3::uuid, voided_at = $4, void_reason = $5 WHERE id = $1::uuid AND facility_id = $2::uuid`,
			old.ID, facilityID, in.By.ID, in.Now, "Replaced by "+Number(d.Type, seq, local.Month(), local.Year())); err != nil {
			return domain.Document{}, fmt.Errorf("void replaced document: %w", err)
		}
	}
	creds, err := json.Marshal(in.Credentials)
	if err != nil {
		return domain.Document{}, fmt.Errorf("marshal credentials: %w", err)
	}
	number := Number(d.Type, seq, local.Month(), local.Year())
	issued := false
	for range 8 {
		sp, err := tx.Begin(ctx) // a savepoint: a collision must not abort the whole transaction
		if err != nil {
			return domain.Document{}, fmt.Errorf("issue savepoint: %w", err)
		}
		_, err = sp.Exec(ctx, `UPDATE documents SET status = 'issued', number = $3, number_year = $4, number_seq = $5, verification_code = $6, issued_by = $7::uuid, issued_at = $8,
			signed_by_name = $9, signer_credentials = $10::jsonb WHERE id = $1::uuid AND facility_id = $2::uuid`,
			id, facilityID, number, local.Year(), seq, s.newCode(), in.By.ID, in.Now, in.SignedBy, creds)
		if err == nil {
			if err := sp.Commit(ctx); err != nil {
				return domain.Document{}, fmt.Errorf("issue savepoint: %w", err)
			}
			issued = true
			break
		}
		_ = sp.Rollback(ctx)
		if !isUnique(err) {
			return domain.Document{}, fmt.Errorf("issue document: %w", err)
		}
	}
	if !issued {
		return domain.Document{}, domain.ErrCodeCollision
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Document{}, fmt.Errorf("issue document: %w", err)
	}
	return s.Get(ctx, facilityID, id)
}

// Void voids an issued document; its number stays.
func (s *Postgres) Void(ctx context.Context, facilityID, id, by, reason string, now time.Time) (domain.Document, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Document{}, fmt.Errorf("void document: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := get(ctx, tx, facilityID, id, true)
	if err != nil {
		return domain.Document{}, err
	}
	if d.Status != domain.StatusIssued {
		return domain.Document{}, domain.ErrNotIssued
	}
	if _, err := tx.Exec(ctx, `UPDATE documents SET status = 'void', voided_by = $3::uuid, voided_at = $4, void_reason = $5 WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, by, now, reason); err != nil {
		return domain.Document{}, fmt.Errorf("void document: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Document{}, fmt.Errorf("void document: %w", err)
	}
	return s.Get(ctx, facilityID, id)
}

// SetBilling records what issuing did to the bill.
func (s *Postgres) SetBilling(ctx context.Context, facilityID, id string, b domain.Billing) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshal billing: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE documents SET billing = $3::jsonb WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID, raw); err != nil {
		return fmt.Errorf("set billing: %w", err)
	}
	return nil
}

// SetAppointment records the follow-up appointment of a control letter.
func (s *Postgres) SetAppointment(ctx context.Context, facilityID, id, appointmentID string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE documents SET appointment_id = $3::uuid WHERE id::text = $1 AND facility_id = $2::uuid AND appointment_id IS NULL`, id, facilityID, appointmentID); err != nil {
		return fmt.Errorf("set appointment: %w", err)
	}
	return nil
}

func like(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(q)
}

// where builds the register filter; withStatus false is for the counters.
func where(facilityID string, f domain.ListFilter, withStatus, withQuery bool) (string, []any) {
	args := []any{facilityID}
	conds := []string{"d.facility_id = $1::uuid"}
	add := func(c string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(c, "?", "$"+strconv.Itoa(len(args))))
	}
	if withStatus && f.Status != "" {
		add("d.status = ?", f.Status)
	}
	if f.Type != "" {
		add("d.type = ?", f.Type)
	}
	if f.PatientID != "" {
		add("d.patient_id = ?::uuid", f.PatientID)
	}
	if f.VisitID != "" {
		add("d.visit_id = ?::uuid", f.VisitID)
	}
	if f.From != "" {
		add("(COALESCE(d.issued_at, d.created_at) AT TIME ZONE 'Asia/Jakarta')::date >= ?::date", f.From)
	}
	if f.To != "" {
		add("(COALESCE(d.issued_at, d.created_at) AT TIME ZONE 'Asia/Jakarta')::date <= ?::date", f.To)
	}
	if withQuery && f.Query != "" {
		args = append(args, like(f.Query)+"%", "%"+like(f.Query)+"%")
		a, b := len(args)-1, len(args)
		conds = append(conds, fmt.Sprintf(`(upper(d.number) LIKE upper($%d) ESCAPE '\' OR d.patient_snapshot->>'name' ILIKE $%d ESCAPE '\' OR d.patient_snapshot->>'mrn' ILIKE $%d ESCAPE '\' OR replace(d.type, '_', ' ') ILIKE $%d ESCAPE '\')`, a, b, a, b))
	}
	return strings.Join(conds, " AND "), args
}

// List returns the register, newest first.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Document, string, error) {
	cond, args := where(facilityID, f, true, true)
	if f.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(f.Cursor)
		at, id, ok := strings.Cut(string(raw), "|")
		if err != nil || !ok {
			return nil, "", domain.ErrInvalidCursor
		}
		ts, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, "", domain.ErrInvalidCursor
		}
		args = append(args, ts, id)
		cond += fmt.Sprintf(` AND (COALESCE(d.issued_at, d.created_at), d.id::text) < ($%d, $%d)`, len(args)-1, len(args))
	}
	limit := f.Limit
	if limit < 1 {
		limit = domain.DefaultLimit
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+from+` WHERE `+cond+` ORDER BY COALESCE(d.issued_at, d.created_at) DESC, d.id::text DESC LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list documents: %w", err)
	}
	defer rows.Close()
	out := []domain.Document{}
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan document: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list documents: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		t := last.CreatedAt
		if last.IssuedAt != nil {
			t = *last.IssuedAt
		}
		next = base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + last.ID))
	}
	return out, next, nil
}

// Counts returns the register's counters; they ignore the status and the search text but respect the other filters.
func (s *Postgres) Counts(ctx context.Context, facilityID string, f domain.ListFilter) (domain.Counts, error) {
	cond, args := where(facilityID, f, false, false)
	var c domain.Counts
	err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE d.status = 'draft')::int, count(*) FILTER (WHERE d.status = 'issued')::int, count(*) FILTER (WHERE d.status = 'void')::int
		FROM documents d WHERE `+cond, args...).Scan(&c.Draft, &c.Issued, &c.Void)
	if err != nil {
		return domain.Counts{}, fmt.Errorf("document counts: %w", err)
	}
	return c, nil
}

// Verify answers the public check: the letter's type, number, dates, signer, facility and patient name, and nothing else. Only issued
// and void letters are found; a draft, a wrong code and a wrong number all read as ErrNotFound.
func (s *Postgres) Verify(ctx context.Context, code, number string) (domain.Verification, error) {
	var v domain.Verification
	err := s.pool.QueryRow(ctx, `SELECT d.type, d.number, d.status, to_char(d.issued_at AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM-DD'),
			COALESCE(to_char(d.voided_at AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM-DD'), ''), COALESCE(d.signed_by_name, ''), f.name, d.patient_snapshot->>'name'
		FROM documents d JOIN facilities f ON f.id = d.facility_id
		WHERE d.verification_code = $1 AND d.status IN ('issued', 'void') AND ($2 = '' OR upper(d.number) = upper($2))`, code, number).
		Scan(&v.Type, &v.Number, &v.Status, &v.IssuedOn, &v.VoidedOn, &v.SignedBy, &v.FacilityName, &v.PatientName)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Verification{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Verification{}, fmt.Errorf("verify document: %w", err)
	}
	return v, nil
}
