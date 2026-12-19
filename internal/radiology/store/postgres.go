// Package store persists radiology orders in Postgres (#68).
package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/radiology/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store over pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `id::text, COALESCE(admission_id::text, ''), COALESCE(patient_id::text, ''), patient_name, bed_name, exam_code, exam, modality, reason, ordered_by::text, ordered_by_name,
	ordered_at, scheduled_at, status, pregnant, pregnancy_override, taken_at, sent_at, report_text, COALESCE(report_by, ''), report_at, critical, COALESCE(phoned_to, '')`

func scan(r pgx.Row) (domain.Order, error) {
	var o domain.Order
	var text *string
	var by, phoned string
	var at *time.Time
	var critical bool
	err := r.Scan(&o.ID, &o.AdmissionID, &o.PatientID, &o.PatientName, &o.Bed, &o.ExamCode, &o.Exam, &o.Modality, &o.Reason, &o.OrderedByID, &o.OrderedBy,
		&o.OrderedAt, &o.ScheduledAt, &o.Status, &o.Pregnant, &o.PregnancyOverride, &o.TakenAt, &o.SentAt, &text, &by, &at, &critical, &phoned)
	if text != nil && at != nil {
		o.Report = &domain.Report{Text: *text, By: by, At: *at, Critical: critical, PhonedTo: phoned}
	}
	return o, err
}

func encodeCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(t.UnixMicro(), 10) + "|" + id))
}

func decodeCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", domain.ErrInvalidCursor
	}
	us, id, ok := strings.Cut(string(b), "|")
	n, perr := strconv.ParseInt(us, 10, 64)
	if !ok || perr != nil || id == "" {
		return time.Time{}, "", domain.ErrInvalidCursor
	}
	return time.UnixMicro(n).UTC(), id, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Create inserts an order. The duplicate index turns a second open order of the same exam, stay and day into ErrDuplicateExam.
func (s *Postgres) Create(ctx context.Context, facilityID string, n domain.NewOrder) (domain.Order, error) {
	o, err := scan(s.pool.QueryRow(ctx, `INSERT INTO radiology_orders (facility_id, admission_id, patient_id, patient_name, bed_name, exam_code, exam, modality, reason,
			ordered_by, ordered_by_name, ordered_at, scheduled_at, status, pregnant, pregnancy_override)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10::uuid, $11, $12, $13, $14, $15, $16) RETURNING `+cols,
		facilityID, n.AdmissionID, n.PatientID, n.PatientName, n.Bed, n.Exam.Code, n.Exam.Label, n.Exam.Modality, n.Reason,
		n.OrderedByID, n.OrderedBy, n.OrderedAt, n.ScheduledAt, n.Status, n.Pregnant, n.PregnancyOverride))
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "radiology_orders_duplicate" {
		return domain.Order{}, domain.ErrDuplicateExam
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("create radiology order: %w", err)
	}
	return o, nil
}

// Get returns an order of the facility.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Order, error) {
	o, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM radiology_orders WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Order{}, domain.ErrOrderNotFound
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("get radiology order: %w", err)
	}
	return o, nil
}

// List pages orders, newest first.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.Filter, loc *time.Location) ([]domain.Order, string, error) {
	var curAt *time.Time
	var curID *string
	if f.Cursor != "" {
		t, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		curAt, curID = &t, &id
	}
	var dayFrom, dayTo *time.Time
	if f.Date != "" {
		d, err := time.ParseInLocation("2006-01-02", f.Date, loc)
		if err != nil {
			return nil, "", domain.ErrInvalidCursor
		}
		e := d.AddDate(0, 0, 1)
		dayFrom, dayTo = &d, &e
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM radiology_orders
		WHERE facility_id = $1::uuid
		  AND ($2 = '' OR status = $2) AND ($3 = '' OR admission_id = NULLIF($3, '')::uuid) AND ($4 = '' OR modality = $4)
		  AND ($5 = '' OR patient_name ILIKE '%' || $5 || '%' OR exam ILIKE '%' || $5 || '%')
		  AND ($6::timestamptz IS NULL OR COALESCE(scheduled_at, ordered_at) >= $6) AND ($7::timestamptz IS NULL OR COALESCE(scheduled_at, ordered_at) < $7)
		  AND ($8::timestamptz IS NULL OR (ordered_at, id) < ($8, $9::uuid))
		ORDER BY ordered_at DESC, id DESC LIMIT $10`,
		facilityID, f.Status, f.AdmissionID, f.Modality, escapeLike(strings.TrimSpace(f.Q)), dayFrom, dayTo, curAt, curID, f.Limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list radiology orders: %w", err)
	}
	defer rows.Close()
	var out []domain.Order
	for rows.Next() {
		o, err := scan(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan radiology order: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = encodeCursor(last.OrderedAt, last.ID)
	}
	if out == nil {
		out = []domain.Order{}
	}
	return out, next, nil
}

// Summary computes the board of the local day containing now.
func (s *Postgres) Summary(ctx context.Context, facilityID string, now time.Time, loc *time.Location) (domain.Summary, error) {
	n := now.In(loc)
	from := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	to := from.AddDate(0, 0, 1)
	var sum domain.Summary
	var avg *float64
	err := s.pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE COALESCE(scheduled_at, ordered_at) >= $2 AND COALESCE(scheduled_at, ordered_at) < $3),
		count(*) FILTER (WHERE COALESCE(scheduled_at, ordered_at) >= $2 AND COALESCE(scheduled_at, ordered_at) < $3 AND status IN ('waiting_for_report', 'reported')),
		count(*) FILTER (WHERE COALESCE(scheduled_at, ordered_at) >= $2 AND COALESCE(scheduled_at, ordered_at) < $3 AND status IN ('ordered', 'scheduled')),
		count(*) FILTER (WHERE status = 'waiting_for_report'),
		count(*) FILTER (WHERE report_at >= $2 AND report_at < $3),
		count(*) FILTER (WHERE report_at >= $2 AND report_at < $3 AND critical),
		avg(extract(epoch FROM report_at - sent_at) / 60) FILTER (WHERE status = 'reported')
		FROM radiology_orders WHERE facility_id = $1::uuid`, facilityID, from, to).
		Scan(&sum.Today, &sum.Done, &sum.Scheduled, &sum.Waiting, &sum.ReportedToday, &sum.CriticalToday, &avg)
	if err != nil {
		return sum, fmt.Errorf("radiology summary: %w", err)
	}
	if avg != nil {
		sum.AvgReportMinutes = int(math.Round(*avg))
	}
	var id string
	var sent time.Time
	err = s.pool.QueryRow(ctx, `SELECT id::text, sent_at FROM radiology_orders WHERE facility_id = $1::uuid AND status = 'waiting_for_report' ORDER BY sent_at, id LIMIT 1`, facilityID).Scan(&id, &sent)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return sum, fmt.Errorf("longest waiting: %w", err)
	}
	if err == nil {
		sum.LongestWaiting = &domain.Longest{ID: id, Minutes: int(now.Sub(sent).Minutes())}
	}
	return sum, nil
}

func (s *Postgres) missing(ctx context.Context, facilityID, id string) error {
	_, err := s.Get(ctx, facilityID, id)
	return err
}

// Take marks the image taken. Only one of several racing takes wins; the others get ErrAlreadyTaken.
func (s *Postgres) Take(ctx context.Context, facilityID, id string, now time.Time) (domain.Order, error) {
	o, err := scan(s.pool.QueryRow(ctx, `UPDATE radiology_orders SET status = 'waiting_for_report', taken_at = $3, sent_at = $3
		WHERE id::text = $1 AND facility_id = $2::uuid AND status IN ('ordered', 'scheduled') RETURNING `+cols, id, facilityID, now))
	if errors.Is(err, pgx.ErrNoRows) {
		if err := s.missing(ctx, facilityID, id); err != nil {
			return domain.Order{}, err
		}
		return domain.Order{}, domain.ErrAlreadyTaken
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("take radiology order: %w", err)
	}
	return o, nil
}

// Resend restarts the waiting clock.
func (s *Postgres) Resend(ctx context.Context, facilityID, id string, now time.Time) (domain.Order, error) {
	o, err := scan(s.pool.QueryRow(ctx, `UPDATE radiology_orders SET sent_at = $3 WHERE id::text = $1 AND facility_id = $2::uuid AND status = 'waiting_for_report' RETURNING `+cols, id, facilityID, now))
	if errors.Is(err, pgx.ErrNoRows) {
		if err := s.missing(ctx, facilityID, id); err != nil {
			return domain.Order{}, err
		}
		return domain.Order{}, domain.ErrBadTransition
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("resend radiology order: %w", err)
	}
	return o, nil
}

// Report stores the finding of an order waiting for it.
func (s *Postgres) Report(ctx context.Context, facilityID, id string, r domain.Report) (domain.Order, error) {
	o, err := scan(s.pool.QueryRow(ctx, `UPDATE radiology_orders SET status = 'reported', report_text = $3, report_by = $4, report_at = $5, critical = $6, phoned_to = NULLIF($7, '')
		WHERE id::text = $1 AND facility_id = $2::uuid AND status = 'waiting_for_report' RETURNING `+cols, id, facilityID, r.Text, r.By, r.At, r.Critical, r.PhonedTo))
	if errors.Is(err, pgx.ErrNoRows) {
		cur, gerr := s.Get(ctx, facilityID, id)
		if gerr != nil {
			return domain.Order{}, gerr
		}
		if cur.Status == domain.StatusReported {
			return domain.Order{}, domain.ErrAlreadyReported
		}
		return domain.Order{}, domain.ErrImageNotTaken
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("report radiology order: %w", err)
	}
	return o, nil
}
