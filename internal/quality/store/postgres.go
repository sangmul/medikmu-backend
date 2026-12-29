// Package store persists the quality data. Every query filters by facility_id.
package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/quality/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func limitOf(n int) int {
	if n <= 0 || n > 10000 {
		return 20
	}
	return n
}

// Cursors are "<date>|<id>", the sort key of every register (newest first).
func encodeCursor(date, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(date + "|" + id))
}

func decodeCursor(s string) (date, id string, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", "", false
	}
	date, id, ok = strings.Cut(string(raw), "|")
	if _, err := time.Parse("2006-01-02", date); err != nil || id == "" {
		return "", "", false
	}
	return date, id, ok
}

type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, v any) {
	w.args = append(w.args, v)
	w.conds = append(w.conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(w.args))))
}

func (w *where) raw(cond string) { w.conds = append(w.conds, cond) }

func (w *where) sql() string { return strings.Join(w.conds, " AND ") }

func (w *where) cursor(col, cursor string) error {
	if cursor == "" {
		return nil
	}
	date, id, ok := decodeCursor(cursor)
	if !ok {
		return domain.ErrBadCursor
	}
	w.args = append(w.args, date, id)
	w.conds = append(w.conds, fmt.Sprintf("(%s, x.id) < ($%d::date, $%d::uuid)", col, len(w.args)-1, len(w.args)))
	return nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// --- incidents ---

const incCols = `x.id::text, x.facility_id::text, x.number, to_char(x.incident_date, 'YYYY-MM-DD'), COALESCE(to_char(x.incident_time, 'HH24:MI'), ''), x.reported_at,
	COALESCE(x.reported_by::text, ''), COALESCE(ru.full_name, ''), x.type, x.category, x.grade, x.location, COALESCE(x.patient_id::text, ''), COALESCE(p.full_name, ''),
	x.description, x.immediate_action, to_char(x.due_date, 'YYYY-MM-DD'), x.status, x.investigation_started_at, COALESCE(iu.full_name, ''), x.closed_at,
	COALESCE(cu.full_name, ''), COALESCE(x.root_cause, ''), COALESCE(x.corrective_action, '')`

// The patient's name is joined at read time (like the consent register) and only the service decides who sees it.
const incFrom = ` FROM incidents x
	LEFT JOIN patients p ON p.id = x.patient_id AND p.facility_id = x.facility_id
	LEFT JOIN users ru ON ru.id = x.reported_by
	LEFT JOIN users iu ON iu.id = x.investigation_by
	LEFT JOIN users cu ON cu.id = x.closed_by`

func scanIncident(row pgx.Row) (domain.Incident, error) {
	var i domain.Incident
	err := row.Scan(&i.ID, &i.FacilityID, &i.Number, &i.Date, &i.Time, &i.ReportedAt, &i.ReportedBy.ID, &i.ReportedBy.Name, &i.Type, &i.Category, &i.Grade, &i.Location,
		&i.PatientID, &i.PatientName, &i.Description, &i.ImmediateAction, &i.DueDate, &i.Status, &i.InvestigationStartedAt, &i.InvestigationBy, &i.ClosedAt, &i.ClosedBy,
		&i.RootCause, &i.CorrectiveAction)
	i.ReportedAt = i.ReportedAt.UTC()
	for _, t := range []**time.Time{&i.InvestigationStartedAt, &i.ClosedAt} {
		if *t != nil {
			u := (*t).UTC()
			*t = &u
		}
	}
	return i, err
}

// InsertIncident implements domain.Store.
func (s *Postgres) InsertIncident(ctx context.Context, in domain.Incident) (domain.Incident, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("insert incident: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var year, seq int
	if _, err := fmt.Sscanf(in.Date[:4], "%d", &year); err != nil {
		return domain.Incident{}, fmt.Errorf("insert incident: date: %w", err)
	}
	// The counter row is locked by the upsert, so concurrent reports of one year queue up and numbers stay gap-free: a failed
	// insert rolls the counter back with it.
	if err := tx.QueryRow(ctx, `INSERT INTO incident_counters (facility_id, year, value) VALUES ($1::uuid, $2, 1)
		ON CONFLICT (facility_id, year) DO UPDATE SET value = incident_counters.value + 1 RETURNING value`, in.FacilityID, year).Scan(&seq); err != nil {
		return domain.Incident{}, fmt.Errorf("insert incident: counter: %w", err)
	}
	number := fmt.Sprintf("INS-%d-%04d", year, seq)
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO incidents (facility_id, number, incident_date, incident_time, reported_at, reported_by, type, category, grade, location, patient_id,
			description, immediate_action, due_date)
		VALUES ($1, $2, $3::date, $4::time, $5, $6, $7, $8, $9, $10, $11::uuid, $12, $13, $14::date) RETURNING id::text`,
		in.FacilityID, number, in.Date, nullable(in.Time), in.ReportedAt, in.ReportedBy.ID, in.Type, in.Category, in.Grade, in.Location, nullable(in.PatientID),
		in.Description, in.ImmediateAction, in.DueDate).Scan(&id); err != nil {
		return domain.Incident{}, fmt.Errorf("insert incident: %w", err)
	}
	out, err := scanIncident(tx.QueryRow(ctx, `SELECT `+incCols+incFrom+` WHERE x.facility_id = $1 AND x.id = $2`, in.FacilityID, id))
	if err != nil {
		return domain.Incident{}, fmt.Errorf("insert incident: read back: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Incident{}, fmt.Errorf("insert incident: %w", err)
	}
	return out, nil
}

// IncidentByID implements domain.Store.
func (s *Postgres) IncidentByID(ctx context.Context, facilityID, id string) (domain.Incident, error) {
	i, err := scanIncident(s.pool.QueryRow(ctx, `SELECT `+incCols+incFrom+` WHERE x.facility_id = $1 AND x.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Incident{}, domain.ErrIncidentNotFound
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("incident by id: %w", err)
	}
	return i, nil
}

func incidentWhere(facilityID string, f domain.IncidentFilter, withStatus bool) *where {
	w := &where{}
	w.add("x.facility_id = ?", facilityID)
	if f.From != "" {
		w.add("x.incident_date >= ?::date", f.From)
	}
	if f.To != "" {
		w.add("x.incident_date <= ?::date", f.To)
	}
	if f.Type != "" {
		w.add("x.type = ?", f.Type)
	}
	if f.Category != "" {
		w.add("x.category = ?", f.Category)
	}
	if f.Grade != "" {
		w.add("x.grade = ?", f.Grade)
	}
	if f.Query != "" {
		w.add(`(x.number ILIKE '%' || ? || '%' ESCAPE '\' OR x.location ILIKE '%' || ? || '%' ESCAPE '\')`, escapeLike(f.Query))
	}
	if withStatus {
		switch f.Status {
		case domain.StatusReported, domain.StatusInvestigating, domain.StatusClosed:
			w.add("x.status = ?", f.Status)
		case domain.StatusOpen:
			w.raw("x.status <> 'closed'")
		case domain.StatusOverdue:
			w.add("x.status <> 'closed' AND x.due_date < ?::date", f.Today)
		}
	}
	return w
}

// ListIncidents implements domain.Store.
func (s *Postgres) ListIncidents(ctx context.Context, facilityID string, f domain.IncidentFilter) (domain.IncidentPage, error) {
	w := incidentWhere(facilityID, f, true)
	if err := w.cursor("x.incident_date", f.Cursor); err != nil {
		return domain.IncidentPage{}, err
	}
	limit := limitOf(f.Limit)
	w.args = append(w.args, limit+1)
	rows, err := s.pool.Query(ctx, `SELECT `+incCols+incFrom+` WHERE `+w.sql()+fmt.Sprintf(` ORDER BY x.incident_date DESC, x.id DESC LIMIT $%d`, len(w.args)), w.args...)
	if err != nil {
		return domain.IncidentPage{}, fmt.Errorf("list incidents: %w", err)
	}
	defer rows.Close()
	var page domain.IncidentPage
	for rows.Next() {
		i, err := scanIncident(rows)
		if err != nil {
			return domain.IncidentPage{}, fmt.Errorf("list incidents: %w", err)
		}
		page.Incidents = append(page.Incidents, i)
	}
	if err := rows.Err(); err != nil {
		return domain.IncidentPage{}, fmt.Errorf("list incidents: %w", err)
	}
	if len(page.Incidents) > limit {
		page.Incidents = page.Incidents[:limit]
		last := page.Incidents[limit-1]
		page.Next = encodeCursor(last.Date, last.ID)
	}
	cw := incidentWhere(facilityID, f, false)
	cw.args = append(cw.args, f.Today)
	today := fmt.Sprintf("$%d::date", len(cw.args))
	err = s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE x.status = 'reported'), count(*) FILTER (WHERE x.status = 'investigating'),
			count(*) FILTER (WHERE x.status = 'closed'), count(*) FILTER (WHERE x.status <> 'closed' AND x.due_date < `+today+`)
		FROM incidents x WHERE `+cw.sql(), cw.args...).Scan(&page.Counts.Reported, &page.Counts.Investigating, &page.Counts.Closed, &page.Counts.Overdue)
	if err != nil {
		return domain.IncidentPage{}, fmt.Errorf("incident counts: %w", err)
	}
	return page, nil
}

// StartReview implements domain.Store.
func (s *Postgres) StartReview(ctx context.Context, facilityID, id, userID string, at time.Time) (domain.Incident, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE incidents SET status = 'investigating', investigation_started_at = $3, investigation_by = $4
		WHERE facility_id = $1 AND id = $2 AND status = 'reported'`, facilityID, id, at, userID)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("start review: %w", err)
	}
	i, err := s.IncidentByID(ctx, facilityID, id)
	if err != nil {
		return domain.Incident{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.Incident{}, domain.ErrReviewAlreadyStarted
	}
	return i, nil
}

// CloseIncident implements domain.Store.
func (s *Postgres) CloseIncident(ctx context.Context, facilityID, id, userID, rootCause, corrective string, at time.Time) (domain.Incident, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE incidents SET status = 'closed', closed_at = $3, closed_by = $4, root_cause = $5, corrective_action = $6
		WHERE facility_id = $1 AND id = $2 AND status = 'investigating'`, facilityID, id, at, userID, rootCause, corrective)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("close incident: %w", err)
	}
	i, err := s.IncidentByID(ctx, facilityID, id)
	if err != nil {
		return domain.Incident{}, err
	}
	if tag.RowsAffected() == 0 {
		if i.Status == domain.StatusClosed {
			return domain.Incident{}, domain.ErrAlreadyClosed
		}
		return domain.Incident{}, domain.ErrReviewNotStarted
	}
	return i, nil
}

// OpenIncidentCounts implements domain.Store.
func (s *Postgres) OpenIncidentCounts(ctx context.Context, facilityID, today string) (int, int, error) {
	var open, overdue int
	err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE due_date < $2::date) FROM incidents WHERE facility_id = $1 AND status <> 'closed'`,
		facilityID, today).Scan(&open, &overdue)
	if err != nil {
		return 0, 0, fmt.Errorf("open incident counts: %w", err)
	}
	return open, overdue, nil
}

// --- hand hygiene ---

const hhCols = `x.id::text, x.facility_id::text, to_char(x.audit_date, 'YYYY-MM-DD'), x.unit, x.observer, x.observed, x.compliant, COALESCE(x.notes, ''), x.recorded_at`

func scanHygiene(row pgx.Row) (domain.HandHygieneAudit, error) {
	var a domain.HandHygieneAudit
	err := row.Scan(&a.ID, &a.FacilityID, &a.Date, &a.Unit, &a.Observer, &a.Observed, &a.Compliant, &a.Notes, &a.RecordedAt)
	a.RecordedAt = a.RecordedAt.UTC()
	return a, err
}

// InsertHygiene implements domain.Store.
func (s *Postgres) InsertHygiene(ctx context.Context, a domain.HandHygieneAudit, userID string) (domain.HandHygieneAudit, error) {
	out, err := scanHygiene(s.pool.QueryRow(ctx, `WITH ins AS (
			INSERT INTO hand_hygiene_audits (facility_id, audit_date, unit, observer, observed, compliant, notes, recorded_by, recorded_at)
			VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9) RETURNING *)
		SELECT `+hhCols+` FROM ins x`, a.FacilityID, a.Date, a.Unit, a.Observer, a.Observed, a.Compliant, nullable(a.Notes), userID, a.RecordedAt))
	if err != nil {
		return domain.HandHygieneAudit{}, fmt.Errorf("insert hand hygiene audit: %w", err)
	}
	return out, nil
}

// ListHygiene implements domain.Store.
func (s *Postgres) ListHygiene(ctx context.Context, facilityID string, f domain.HygieneFilter) ([]domain.HandHygieneAudit, string, error) {
	w := &where{}
	w.add("x.facility_id = ?", facilityID)
	if f.From != "" {
		w.add("x.audit_date >= ?::date", f.From)
	}
	if f.To != "" {
		w.add("x.audit_date <= ?::date", f.To)
	}
	if f.Unit != "" {
		w.add("x.unit = ?", f.Unit)
	}
	if err := w.cursor("x.audit_date", f.Cursor); err != nil {
		return nil, "", err
	}
	limit := limitOf(f.Limit)
	w.args = append(w.args, limit+1)
	rows, err := s.pool.Query(ctx, `SELECT `+hhCols+` FROM hand_hygiene_audits x WHERE `+w.sql()+fmt.Sprintf(` ORDER BY x.audit_date DESC, x.id DESC LIMIT $%d`, len(w.args)), w.args...)
	if err != nil {
		return nil, "", fmt.Errorf("list hand hygiene audits: %w", err)
	}
	defer rows.Close()
	var out []domain.HandHygieneAudit
	for rows.Next() {
		a, err := scanHygiene(rows)
		if err != nil {
			return nil, "", fmt.Errorf("list hand hygiene audits: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list hand hygiene audits: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeCursor(out[limit-1].Date, out[limit-1].ID)
	}
	return out, next, nil
}

// HygieneMonth implements domain.Store: total compliant over total observed moments of the month.
func (s *Postgres) HygieneMonth(ctx context.Context, facilityID, month, unit string) (domain.MonthRate, error) {
	r := domain.MonthRate{Month: month}
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(observed), 0)::int, COALESCE(sum(compliant), 0)::int FROM hand_hygiene_audits
		WHERE facility_id = $1 AND to_char(audit_date, 'YYYY-MM') = $2 AND ($3 = '' OR unit = $3)`, facilityID, month, unit).Scan(&r.Observed, &r.Compliant)
	if err != nil {
		return domain.MonthRate{}, fmt.Errorf("hand hygiene month: %w", err)
	}
	return r, nil
}

// --- waste ---

// wasteLimit is the storage limit in days of a row, built from the domain table so there is one source of truth.
func wasteLimit() string {
	cats := make([]string, 0, len(domain.WasteMaxDays))
	for c := range domain.WasteMaxDays {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	var b strings.Builder
	b.WriteString("CASE x.category")
	for _, c := range cats {
		fmt.Fprintf(&b, " WHEN '%s' THEN %d", c, domain.WasteMaxDays[c])
	}
	b.WriteString(" ELSE 0 END")
	return b.String()
}

const wasteCols = `x.id::text, x.facility_id::text, to_char(x.waste_date, 'YYYY-MM-DD'), x.category, x.kg::float8, x.stored_at, COALESCE(ru.full_name, ''), x.recorded_at,
	COALESCE(to_char(x.handover_date, 'YYYY-MM-DD'), ''), COALESCE(x.handover_transporter, ''), COALESCE(x.handover_manifest, ''), COALESCE(hu.full_name, '')`

const wasteFrom = ` FROM waste_entries x LEFT JOIN users ru ON ru.id = x.recorded_by LEFT JOIN users hu ON hu.id = x.handover_by`

func scanWaste(row pgx.Row) (domain.WasteEntry, error) {
	var w domain.WasteEntry
	var h domain.Handover
	err := row.Scan(&w.ID, &w.FacilityID, &w.Date, &w.Category, &w.KG, &w.StoredAt, &w.RecordedBy, &w.RecordedAt, &h.Date, &h.Transporter, &h.Manifest, &h.By)
	w.RecordedAt = w.RecordedAt.UTC()
	if h.Date != "" {
		w.Handover = &h
	}
	return w, err
}

// InsertWaste implements domain.Store.
func (s *Postgres) InsertWaste(ctx context.Context, w domain.WasteEntry, userID string) (domain.WasteEntry, error) {
	var id string
	if err := s.pool.QueryRow(ctx, `INSERT INTO waste_entries (facility_id, waste_date, category, kg, stored_at, recorded_by, recorded_at)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7) RETURNING id::text`, w.FacilityID, w.Date, w.Category, w.KG, w.StoredAt, userID, w.RecordedAt).Scan(&id); err != nil {
		return domain.WasteEntry{}, fmt.Errorf("insert waste entry: %w", err)
	}
	return s.wasteByID(ctx, w.FacilityID, id)
}

func (s *Postgres) wasteByID(ctx context.Context, facilityID, id string) (domain.WasteEntry, error) {
	w, err := scanWaste(s.pool.QueryRow(ctx, `SELECT `+wasteCols+wasteFrom+` WHERE x.facility_id = $1 AND x.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.WasteEntry{}, domain.ErrEntryNotFound
	}
	if err != nil {
		return domain.WasteEntry{}, fmt.Errorf("waste entry: %w", err)
	}
	return w, nil
}

func wasteWhere(facilityID string, f domain.WasteFilter) *where {
	w := &where{}
	w.add("x.facility_id = ?", facilityID)
	if f.Category != "" {
		w.add("x.category = ?", f.Category)
	}
	if f.From != "" {
		w.add("x.waste_date >= ?::date", f.From)
	}
	if f.To != "" {
		w.add("x.waste_date <= ?::date", f.To)
	}
	return w
}

// ListWaste implements domain.Store.
func (s *Postgres) ListWaste(ctx context.Context, facilityID string, f domain.WasteFilter) (domain.WastePage, error) {
	limitDays := wasteLimit()
	w := wasteWhere(facilityID, f)
	switch f.Status {
	case "stored":
		w.raw("x.handover_date IS NULL")
	case "handed_over":
		w.raw("x.handover_date IS NOT NULL")
	case "overdue":
		w.add("x.handover_date IS NULL AND (?::date - x.waste_date) > "+limitDays, f.Today)
	}
	if err := w.cursor("x.waste_date", f.Cursor); err != nil {
		return domain.WastePage{}, err
	}
	limit := limitOf(f.Limit)
	w.args = append(w.args, limit+1)
	rows, err := s.pool.Query(ctx, `SELECT `+wasteCols+wasteFrom+` WHERE `+w.sql()+fmt.Sprintf(` ORDER BY x.waste_date DESC, x.id DESC LIMIT $%d`, len(w.args)), w.args...)
	if err != nil {
		return domain.WastePage{}, fmt.Errorf("list waste: %w", err)
	}
	defer rows.Close()
	var page domain.WastePage
	for rows.Next() {
		e, err := scanWaste(rows)
		if err != nil {
			return domain.WastePage{}, fmt.Errorf("list waste: %w", err)
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return domain.WastePage{}, fmt.Errorf("list waste: %w", err)
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.Next = encodeCursor(page.Entries[limit-1].Date, page.Entries[limit-1].ID)
	}
	tw := wasteWhere(facilityID, f)
	tw.raw("x.handover_date IS NULL")
	tw.args = append(tw.args, f.Today)
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(sum(x.kg), 0)::float8, count(*) FILTER (WHERE ($`+fmt.Sprint(len(tw.args))+`::date - x.waste_date) > `+limitDays+`)
		FROM waste_entries x WHERE `+tw.sql(), tw.args...).Scan(&page.StoredKG, &page.OverdueCount)
	if err != nil {
		return domain.WastePage{}, fmt.Errorf("waste totals: %w", err)
	}
	return page, nil
}

// HandOver implements domain.Store.
func (s *Postgres) HandOver(ctx context.Context, facilityID, id, userID string, h domain.Handover) (domain.WasteEntry, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE waste_entries SET handover_date = $3::date, handover_transporter = $4, handover_manifest = $5, handover_by = $6
		WHERE facility_id = $1 AND id = $2 AND handover_date IS NULL AND waste_date <= $3::date`, facilityID, id, h.Date, h.Transporter, h.Manifest, userID)
	if err != nil {
		return domain.WasteEntry{}, fmt.Errorf("hand over waste: %w", err)
	}
	w, err := s.wasteByID(ctx, facilityID, id)
	if err != nil {
		return domain.WasteEntry{}, err
	}
	if tag.RowsAffected() == 0 {
		if w.Handover == nil {
			return domain.WasteEntry{}, domain.ErrBeforeStorage
		}
		return domain.WasteEntry{}, domain.ErrAlreadyHandedOver
	}
	return w, nil
}

// OverdueWasteCount implements domain.Store.
func (s *Postgres) OverdueWasteCount(ctx context.Context, facilityID, today string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM waste_entries x WHERE x.facility_id = $1 AND x.handover_date IS NULL AND ($2::date - x.waste_date) > `+wasteLimit(),
		facilityID, today).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("overdue waste: %w", err)
	}
	return n, nil
}
