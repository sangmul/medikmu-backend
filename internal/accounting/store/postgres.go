// Package store persists manual journal entries, day closes and BPJS claims. Every query filters by facility_id.
package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

var _ domain.Store = (*Postgres)(nil)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isUnique(err error, constraint string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && (constraint == "" || pe.ConstraintName == constraint)
}

// Timezone returns the facility's zone name.
func (s *Postgres) Timezone(ctx context.Context, facilityID string) (string, error) {
	var tz string
	if err := s.pool.QueryRow(ctx, `SELECT timezone FROM facilities WHERE id = $1::uuid`, facilityID).Scan(&tz); err != nil {
		return "", fmt.Errorf("facility timezone: %w", err)
	}
	return tz, nil
}

const entryCols = `e.id::text, e.at, e.memo, e.ref, COALESCE(e.reverses, ''), e.source`

func (s *Postgres) lines(ctx context.Context, facilityID string, entries []domain.Entry, ids []string) error {
	if len(entries) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT entry_id::text, account, debit, credit FROM journal_manual_lines
		WHERE facility_id = $1::uuid AND entry_id::text = ANY($2) ORDER BY entry_id, position`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("manual lines: %w", err)
	}
	defer rows.Close()
	idx := map[string]int{}
	for i, id := range ids {
		idx[id] = i
	}
	for rows.Next() {
		var id string
		var l domain.Line
		if err := rows.Scan(&id, &l.Account, &l.Debit, &l.Credit); err != nil {
			return fmt.Errorf("scan manual line: %w", err)
		}
		entries[idx[id]].Lines = append(entries[idx[id]].Lines, l)
	}
	return rows.Err()
}

func (s *Postgres) readEntries(ctx context.Context, facilityID string, rows pgx.Rows) ([]domain.Entry, error) {
	var out []domain.Entry
	var ids []string
	for rows.Next() {
		var e domain.Entry
		var id string
		if err := rows.Scan(&id, &e.At, &e.Memo, &e.Ref, &e.Reverses, &e.Source); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan manual entry: %w", err)
		}
		e.ID = "manual:" + id
		out = append(out, e)
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, s.lines(ctx, facilityID, out, ids)
}

// ManualBetween returns the stored entries with at in [from, to).
func (s *Postgres) ManualBetween(ctx context.Context, facilityID string, from, to time.Time) ([]domain.Entry, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+entryCols+` FROM journal_manual_entries e WHERE e.facility_id = $1::uuid AND e.at >= $2 AND e.at < $3 ORDER BY e.at, e.id`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("manual entries: %w", err)
	}
	return s.readEntries(ctx, facilityID, rows)
}

// ManualEntry returns one stored entry by the uuid part of its id.
func (s *Postgres) ManualEntry(ctx context.Context, facilityID, id string) (domain.Entry, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+entryCols+` FROM journal_manual_entries e WHERE e.facility_id = $1::uuid AND e.id::text = $2`, facilityID, id)
	if err != nil {
		return domain.Entry{}, fmt.Errorf("manual entry: %w", err)
	}
	es, err := s.readEntries(ctx, facilityID, rows)
	if err != nil {
		return domain.Entry{}, err
	}
	if len(es) == 0 {
		return domain.Entry{}, domain.ErrEntryNotFound
	}
	return es[0], nil
}

// IsReversed reports whether the entry already has a reversal.
func (s *Postgres) IsReversed(ctx context.Context, facilityID, entryID string) (bool, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_manual_entries WHERE facility_id = $1::uuid AND reverses = $2)`, facilityID, entryID).Scan(&ok); err != nil {
		return false, fmt.Errorf("reversal lookup: %w", err)
	}
	return ok, nil
}

// CreateEntry stores the entry and its lines in one transaction.
func (s *Postgres) CreateEntry(ctx context.Context, facilityID, by string, e domain.Entry) (domain.Entry, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Entry{}, fmt.Errorf("begin entry: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := insertEntry(ctx, tx, facilityID, by, e)
	if err != nil {
		return domain.Entry{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Entry{}, fmt.Errorf("commit entry: %w", err)
	}
	return out, nil
}

func insertEntry(ctx context.Context, tx pgx.Tx, facilityID, by string, e domain.Entry) (domain.Entry, error) {
	if e.Source == "" {
		e.Source = domain.SourceManual
	}
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO journal_manual_entries (facility_id, at, memo, ref, reverses, created_by, source)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, ''), NULLIF($6, '')::uuid, $7) RETURNING id::text`, facilityID, e.At, e.Memo, e.Ref, e.Reverses, by, e.Source).Scan(&id)
	if isUnique(err, "journal_manual_entries_reverses_uidx") {
		return domain.Entry{}, domain.ErrAlreadyReversed
	}
	if err != nil {
		return domain.Entry{}, fmt.Errorf("insert entry: %w", err)
	}
	for i, l := range e.Lines {
		if _, err := tx.Exec(ctx, `INSERT INTO journal_manual_lines (entry_id, facility_id, position, account, debit, credit) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)`,
			id, facilityID, i, l.Account, l.Debit, l.Credit); err != nil {
			return domain.Entry{}, fmt.Errorf("insert entry line: %w", err)
		}
	}
	e.ID, e.Auto = "manual:"+id, false
	return e, nil
}

const closeCols = `c.id::text, to_char(c.close_date, 'YYYY-MM-DD'), c.closed_at, COALESCE(c.closed_by::text, ''), COALESCE(u.full_name, ''),
	c.expected_cash, c.counted_cash, c.difference, c.reason, c.fees, c.needs_review`
const closeFrom = ` FROM day_closes c LEFT JOIN users u ON u.id = c.closed_by`

func scanClose(r pgx.Row) (domain.DayClose, error) {
	var c domain.DayClose
	err := r.Scan(&c.ID, &c.Date, &c.ClosedAt, &c.ClosedByID, &c.ClosedByName, &c.ExpectedCash, &c.CountedCash, &c.Difference, &c.Reason, &c.Fees, &c.NeedsReview)
	return c, err
}

// CreateDayClose stores a close; one per date.
func (s *Postgres) CreateDayClose(ctx context.Context, facilityID, by string, c domain.DayClose) (domain.DayClose, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO day_closes (facility_id, close_date, closed_by, expected_cash, counted_cash, difference, reason, fees, needs_review)
		VALUES ($1::uuid, $2::date, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9) RETURNING id::text`,
		facilityID, c.Date, by, c.ExpectedCash, c.CountedCash, c.Difference, c.Reason, c.Fees, c.NeedsReview).Scan(&id)
	if isUnique(err, "day_closes_date_uidx") {
		return domain.DayClose{}, domain.ErrDayAlreadyClosed
	}
	if err != nil {
		return domain.DayClose{}, fmt.Errorf("insert day close: %w", err)
	}
	return scanClose(s.pool.QueryRow(ctx, `SELECT `+closeCols+closeFrom+` WHERE c.facility_id = $1::uuid AND c.id = $2::uuid`, facilityID, id))
}

// DayClose returns the close of a date, nil when open.
func (s *Postgres) DayClose(ctx context.Context, facilityID, date string) (*domain.DayClose, error) {
	c, err := scanClose(s.pool.QueryRow(ctx, `SELECT `+closeCols+closeFrom+` WHERE c.facility_id = $1::uuid AND c.close_date = $2::date`, facilityID, date))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("day close: %w", err)
	}
	return &c, nil
}

// DayClosesBetween lists closes with close_date in [from, to], newest day first, starting after the cursor date.
func (s *Postgres) DayClosesBetween(ctx context.Context, facilityID, from, to, after string, limit int) ([]domain.DayClose, error) {
	q := `SELECT ` + closeCols + closeFrom + ` WHERE c.facility_id = $1::uuid AND c.close_date >= $2::date AND c.close_date <= $3::date
		AND ($4 = '' OR c.close_date < NULLIF($4, '')::date) ORDER BY c.close_date DESC LIMIT $5`
	rows, err := s.pool.Query(ctx, q, facilityID, from, to, after, limit)
	if err != nil {
		return nil, fmt.Errorf("day closes: %w", err)
	}
	defer rows.Close()
	var out []domain.DayClose
	for rows.Next() {
		c, err := scanClose(rows)
		if err != nil {
			return nil, fmt.Errorf("scan day close: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const claimCols = `c.id::text, c.number, to_char(c.date_from, 'YYYY-MM-DD'), to_char(c.date_to, 'YYYY-MM-DD'), c.total, c.status, c.reference, c.created_at, c.submitted_at, c.paid_at`

func scanClaim(r pgx.Row) (domain.Claim, error) {
	var c domain.Claim
	err := r.Scan(&c.ID, &c.Number, &c.From, &c.To, &c.Total, &c.Status, &c.Reference, &c.CreatedAt, &c.SubmittedAt, &c.PaidAt)
	return c, err
}

func (s *Postgres) items(ctx context.Context, facilityID string, claims []domain.Claim) error {
	if len(claims) == 0 {
		return nil
	}
	ids := make([]string, len(claims))
	idx := map[string]int{}
	for i, c := range claims {
		ids[i] = c.ID
		idx[c.ID] = i
	}
	rows, err := s.pool.Query(ctx, `SELECT claim_id::text, kind, item_id, label, amount, to_char(item_date, 'YYYY-MM-DD'), dx FROM bpjs_claim_items
		WHERE facility_id = $1::uuid AND claim_id::text = ANY($2) ORDER BY claim_id, position`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("claim items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid string
		var it domain.ClaimItem
		var raw []byte
		if err := rows.Scan(&cid, &it.Kind, &it.ID, &it.Label, &it.Amount, &it.Date, &raw); err != nil {
			return fmt.Errorf("scan claim item: %w", err)
		}
		it.Dx = []domain.Dx{}
		var dx []struct {
			Code    string `json:"code"`
			Title   string `json:"title"`
			Primary bool   `json:"primary"`
		}
		if err := json.Unmarshal(raw, &dx); err != nil {
			return fmt.Errorf("claim item dx: %w", err)
		}
		for _, d := range dx {
			it.Dx = append(it.Dx, domain.Dx{Code: d.Code, Title: d.Title, Primary: d.Primary})
		}
		claims[idx[cid]].Items = append(claims[idx[cid]].Items, it)
	}
	return rows.Err()
}

// CreateClaim stores a draft claim with its items and its number.
func (s *Postgres) CreateClaim(ctx context.Context, facilityID, by string, c domain.Claim, now time.Time) (domain.Claim, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Claim{}, fmt.Errorf("begin claim: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	year := now.Year()
	var seq int64
	if err := tx.QueryRow(ctx, `INSERT INTO claim_counters (facility_id, year, value) VALUES ($1::uuid, $2, 1)
		ON CONFLICT (facility_id, year) DO UPDATE SET value = claim_counters.value + 1 RETURNING value`, facilityID, year).Scan(&seq); err != nil {
		return domain.Claim{}, fmt.Errorf("claim counter: %w", err)
	}
	c.Number = fmt.Sprintf("CLM-%02d-%04d", year%100, seq)
	if err := tx.QueryRow(ctx, `INSERT INTO bpjs_claims (facility_id, number, status, total, date_from, date_to, created_by, created_at)
		VALUES ($1::uuid, $2, 'draft', $3, $4::date, $5::date, NULLIF($6, '')::uuid, $7) RETURNING id::text`,
		facilityID, c.Number, c.Total, c.From, c.To, by, now).Scan(&c.ID); err != nil {
		return domain.Claim{}, fmt.Errorf("insert claim: %w", err)
	}
	for i, it := range c.Items {
		type dx struct {
			Code    string `json:"code"`
			Title   string `json:"title"`
			Primary bool   `json:"primary"`
		}
		list := make([]dx, 0, len(it.Dx))
		for _, d := range it.Dx {
			list = append(list, dx{d.Code, d.Title, d.Primary})
		}
		raw, _ := json.Marshal(list)
		_, err := tx.Exec(ctx, `INSERT INTO bpjs_claim_items (claim_id, facility_id, position, kind, item_id, label, amount, item_date, dx)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::date, $9)`, c.ID, facilityID, i, it.Kind, it.ID, it.Label, it.Amount, it.Date, raw)
		if isUnique(err, "bpjs_claim_items_item_uidx") {
			return domain.Claim{}, domain.ErrItemAlreadyClaimed
		}
		if err != nil {
			return domain.Claim{}, fmt.Errorf("insert claim item: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Claim{}, fmt.Errorf("commit claim: %w", err)
	}
	c.CreatedAt, c.Status = now, domain.ClaimDraft
	return c, nil
}

// Claim returns one claim with its items.
func (s *Postgres) Claim(ctx context.Context, facilityID, id string) (domain.Claim, error) {
	c, err := scanClaim(s.pool.QueryRow(ctx, `SELECT `+claimCols+` FROM bpjs_claims c WHERE c.facility_id = $1::uuid AND c.id::text = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Claim{}, domain.ErrClaimNotFound
	}
	if err != nil {
		return domain.Claim{}, fmt.Errorf("claim: %w", err)
	}
	cs := []domain.Claim{c}
	if err := s.items(ctx, facilityID, cs); err != nil {
		return domain.Claim{}, err
	}
	return cs[0], nil
}

// ListClaims lists claims newest first. The cursor is base64 of "<created_at nanos>|<id>".
func (s *Postgres) ListClaims(ctx context.Context, facilityID, status, cursor string, limit int) ([]domain.Claim, error) {
	var at time.Time
	var cid string
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		parts := strings.SplitN(string(raw), "|", 2)
		if err != nil || len(parts) != 2 {
			return nil, domain.ErrInvalidCursor
		}
		n, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return nil, domain.ErrInvalidCursor
		}
		at, cid = time.Unix(0, n).UTC(), parts[1]
		if !uuidRe.MatchString(cid) {
			return nil, domain.ErrInvalidCursor
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+claimCols+` FROM bpjs_claims c WHERE c.facility_id = $1::uuid AND ($2 = '' OR c.status = $2)
		AND ($3 = '' OR (c.created_at, c.id) < ($4::timestamptz, $3::uuid)) ORDER BY c.created_at DESC, c.id DESC LIMIT $5`, facilityID, status, cid, at, limit)
	if err != nil {
		return nil, fmt.Errorf("list claims: %w", err)
	}
	var out []domain.Claim
	for rows.Next() {
		c, err := scanClaim(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan claim: %w", err)
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, s.items(ctx, facilityID, out)
}

// ClaimedItems returns the "kind:id" keys of every claimed item.
func (s *Postgres) ClaimedItems(ctx context.Context, facilityID string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT kind, item_id FROM bpjs_claim_items WHERE facility_id = $1::uuid`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("claimed items: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var k, id string
		if err := rows.Scan(&k, &id); err != nil {
			return nil, fmt.Errorf("scan claimed item: %w", err)
		}
		out[k+":"+id] = true
	}
	return out, rows.Err()
}

// move locks the claim, lets check approve and applies the update.
func (s *Postgres) move(ctx context.Context, facilityID, id string, check func(domain.Claim) error, update string, args ...any) (domain.Claim, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Claim{}, fmt.Errorf("begin claim move: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := scanClaim(tx.QueryRow(ctx, `SELECT `+claimCols+` FROM bpjs_claims c WHERE c.facility_id = $1::uuid AND c.id::text = $2 FOR UPDATE`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Claim{}, domain.ErrClaimNotFound
	}
	if err != nil {
		return domain.Claim{}, fmt.Errorf("lock claim: %w", err)
	}
	if err := check(cur); err != nil {
		return domain.Claim{}, err
	}
	if _, err := tx.Exec(ctx, update, append([]any{facilityID, cur.ID}, args...)...); err != nil {
		return domain.Claim{}, fmt.Errorf("update claim: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Claim{}, fmt.Errorf("commit claim move: %w", err)
	}
	return s.Claim(ctx, facilityID, cur.ID)
}

// Submit moves a draft to submitted.
func (s *Postgres) Submit(ctx context.Context, facilityID, id string, at time.Time) (domain.Claim, error) {
	return s.move(ctx, facilityID, id, func(c domain.Claim) error {
		if c.Status != domain.ClaimDraft {
			return domain.ErrInvalidTransition
		}
		return nil
	}, `UPDATE bpjs_claims SET status = 'submitted', submitted_at = $3 WHERE facility_id = $1::uuid AND id = $2::uuid`, at)
}

// MarkPaid moves a submitted claim to paid.
func (s *Postgres) MarkPaid(ctx context.Context, facilityID, id, reference string, paidAt time.Time, check func(domain.Claim) error) (domain.Claim, error) {
	return s.move(ctx, facilityID, id, check, `UPDATE bpjs_claims SET status = 'paid', paid_at = $3, reference = $4 WHERE facility_id = $1::uuid AND id = $2::uuid`, paidAt, reference)
}

// ClaimsPaidBetween lists the claims paid in [from, to).
func (s *Postgres) ClaimsPaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]domain.Claim, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+claimCols+` FROM bpjs_claims c WHERE c.facility_id = $1::uuid AND c.paid_at >= $2 AND c.paid_at < $3 ORDER BY c.paid_at`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("paid claims: %w", err)
	}
	defer rows.Close()
	var out []domain.Claim
	for rows.Next() {
		c, err := scanClaim(rows)
		if err != nil {
			return nil, fmt.Errorf("scan paid claim: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
