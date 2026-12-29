package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

// Results (Phase 2 #21). The visit hold of a result is read from its order (lab_orders.wait_for_visit), so there is
// one source of truth. Writes that need to see other rows (the order completes, the visit returns from the lab) run
// in one transaction that only ever uses its own connection; the saved row is re-read after commit.

const resultCols = `r.id::text, r.accession, r.order_id::text, o.order_number, r.patient_id::text, p.full_name, p.mrn, p.birth_date::text, p.sex,
	COALESCE(o.appointment_id::text, ''), r.test_code, t.name, r.status, COALESCE(r.flag, ''), o.priority, o.destination,
	COALESCE(o.external_lab_name, ''), o.wait_for_visit, o.reason, o.ordered_by::text, COALESCE(ob.full_name, ''), o.status,
	r.result_values, r.lab_comment, COALESCE(r.result_file_id::text, ''), COALESCE(r.entered_by::text, ''), COALESCE(eb.full_name, ''),
	r.entered_at, COALESCE(r.reviewed_by::text, ''), COALESCE(rb.full_name, ''), r.reviewed_at, r.interpretation, r.collected_at,
	r.resulted_at, COALESCE(to_char(r.resulted_at AT TIME ZONE f.timezone, 'YYYY-MM-DD'), ''), r.created_at`

const resultFrom = `
	FROM lab_results r
	JOIN lab_orders o ON o.id = r.order_id AND o.facility_id = r.facility_id
	JOIN patients p ON p.id = r.patient_id AND p.facility_id = r.facility_id
	JOIN lab_tests t ON t.code = r.test_code
	JOIN facilities f ON f.id = r.facility_id
	LEFT JOIN users ob ON ob.id = o.ordered_by
	LEFT JOIN users eb ON eb.id = r.entered_by
	LEFT JOIN users rb ON rb.id = r.reviewed_by`

func scanResult(row pgx.Row) (domain.Result, error) {
	var r domain.Result
	var raw []byte
	var enteredBy, enteredName, reviewedBy, reviewedName string
	err := row.Scan(&r.ID, &r.Accession, &r.OrderID, &r.OrderNumber, &r.Patient.ID, &r.Patient.FullName, &r.Patient.MRN, &r.Patient.BirthDate, &r.Patient.Sex,
		&r.VisitID, &r.TestCode, &r.TestName, &r.Status, &r.Flag, &r.Priority, &r.Destination, &r.ExternalLabName, &r.WaitForVisit, &r.Reason,
		&r.OrderedBy.ID, &r.OrderedBy.FullName, &r.OrderStatus, &raw, &r.Comment, &r.FileID, &enteredBy, &enteredName, &r.EnteredAt,
		&reviewedBy, &reviewedName, &r.ReviewedAt, &r.Interpretation, &r.CollectedAt, &r.ResultedAt, &r.Day, &r.CreatedAt)
	if err != nil {
		return domain.Result{}, err
	}
	r.Values = []domain.Value{}
	if err := json.Unmarshal(raw, &r.Values); err != nil {
		return domain.Result{}, fmt.Errorf("decode result values: %w", err)
	}
	if enteredBy != "" {
		r.EnteredBy = &domain.Person{ID: enteredBy, FullName: enteredName}
	}
	if reviewedBy != "" {
		r.ReviewedBy = &domain.Person{ID: reviewedBy, FullName: reviewedName}
	}
	r.CreatedAt = r.CreatedAt.UTC()
	for _, t := range []**time.Time{&r.EnteredAt, &r.ReviewedAt, &r.CollectedAt, &r.ResultedAt} {
		if *t != nil {
			u := (**t).UTC()
			*t = &u
		}
	}
	return r, nil
}

// resultFilterSQL is the WHERE of a filtered list; the status tab is $2 and every other filter follows. Arguments:
// $1 facility, $2 status, $3 patient, $4 order, $5 destination, $6 test code, $7 from, $8 to, $9 resulted only.
const resultFilterSQL = `
	WHERE r.facility_id = $1 AND r.status <> 'cancelled'
	  AND ($3::text = '' OR r.patient_id = $3::uuid)
	  AND ($4::text = '' OR r.order_id = $4::uuid)
	  AND ($5::text = '' OR o.destination = $5)
	  AND ($6::text = '' OR r.test_code = $6)
	  AND ($7::text = '' OR COALESCE(r.resulted_at, r.created_at) >= ($7::date)::timestamp AT TIME ZONE f.timezone)
	  AND ($8::text = '' OR COALESCE(r.resulted_at, r.created_at) < (($8::date) + 1)::timestamp AT TIME ZONE f.timezone)
	  AND (NOT $9::boolean OR r.status = 'resulted')`

const statusSQL = `
	  AND ($2::text IN ('', 'all')
	       OR ($2 = 'pending' AND r.status IN ('waiting_for_sample', 'sent_external'))
	       OR ($2 = 'to_review' AND r.status = 'resulted' AND r.reviewed_at IS NULL)
	       OR ($2 = 'abnormal' AND r.status = 'resulted' AND r.reviewed_at IS NULL AND r.flag = 'abnormal')
	       OR ($2 = 'reviewed' AND r.reviewed_at IS NOT NULL))`

func validOptionalID(ids ...string) bool {
	for _, id := range ids {
		if id != "" && !uuidRe.MatchString(id) {
			return false
		}
	}
	return true
}

// ListResults returns a page of results, newest first, with one extra row when there is a next page.
func (s *Postgres) ListResults(ctx context.Context, facilityID string, f domain.ResultFilter) ([]domain.Result, error) {
	if !uuidRe.MatchString(facilityID) || !validOptionalID(f.PatientID, f.OrderID) {
		return nil, nil
	}
	var cursorAt *time.Time
	cursorID := "00000000-0000-0000-0000-000000000000"
	if f.Cursor != nil {
		cursorAt, cursorID = &f.Cursor.At, f.Cursor.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+resultCols+resultFrom+resultFilterSQL+statusSQL+`
		  AND ($10::timestamptz IS NULL OR (COALESCE(r.resulted_at, r.created_at), r.id) < ($10, $11::uuid))
		ORDER BY COALESCE(r.resulted_at, r.created_at) DESC, r.id DESC LIMIT $12`,
		facilityID, f.Status, f.PatientID, f.OrderID, f.Destination, f.TestCode, f.From, f.To, f.ResultedOnly, cursorAt, cursorID, f.Limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Result
	for rows.Next() {
		r, err := scanResult(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResultCounts counts the tabs of the list under every filter except the status tab and the page.
func (s *Postgres) ResultCounts(ctx context.Context, facilityID string, f domain.ResultFilter) (domain.ResultCounts, error) {
	var c domain.ResultCounts
	if !uuidRe.MatchString(facilityID) || !validOptionalID(f.PatientID, f.OrderID) {
		return c, nil
	}
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)::int,
		       (count(*) FILTER (WHERE r.status IN ('waiting_for_sample', 'sent_external')))::int,
		       (count(*) FILTER (WHERE r.status = 'resulted' AND r.reviewed_at IS NULL))::int,
		       (count(*) FILTER (WHERE r.status = 'resulted' AND r.reviewed_at IS NULL AND r.flag = 'abnormal'))::int,
		       (count(*) FILTER (WHERE r.reviewed_at IS NOT NULL))::int`+resultFrom+resultFilterSQL+` AND $2::text IS NOT NULL`,
		facilityID, "", f.PatientID, f.OrderID, f.Destination, f.TestCode, f.From, f.To, f.ResultedOnly).
		Scan(&c.All, &c.Pending, &c.ToReview, &c.Abnormal, &c.Reviewed)
	return c, err
}

// GetResult returns one result with the catalog analytes of its test.
func (s *Postgres) GetResult(ctx context.Context, facilityID, id string) (domain.Result, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Result{}, domain.ErrNotFound
	}
	r, err := scanResult(s.pool.QueryRow(ctx, `SELECT `+resultCols+resultFrom+` WHERE r.facility_id = $1 AND r.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Result{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Result{}, err
	}
	tests := []domain.Test{{Code: r.TestCode}}
	if err := s.attachAnalytes(ctx, tests); err != nil {
		return domain.Result{}, err
	}
	r.Analytes = tests[0].Analytes
	return r, nil
}

// SaveResult writes an entry. Lock order, for every writer: the visit's advisory lock (only for an order tied to a
// visit), then the order row, then the result row. The advisory lock serializes the holders of one visit, so of two
// nurses entering the last two held results exactly one sees the other already in and reports LastHeld; the order lock
// serializes the results of one order, so exactly one completes it. Order cancelling takes the order row first too.
func (s *Postgres) SaveResult(ctx context.Context, facilityID, id string, in domain.ResultSave) (domain.Saved, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Saved{}, domain.ErrNotFound
	}
	saved, err := s.saveTx(ctx, facilityID, id, in)
	if err != nil {
		return domain.Saved{}, err
	}
	saved.Result, err = s.GetResult(ctx, facilityID, id) // after the transaction: it uses the pool
	return saved, err
}

func (s *Postgres) saveTx(ctx context.Context, facilityID, id string, in domain.ResultSave) (domain.Saved, error) {
	var saved domain.Saved
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return saved, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var orderID string
	var visitID *string
	err = tx.QueryRow(ctx, `
		SELECT o.id::text, o.appointment_id::text FROM lab_results r JOIN lab_orders o ON o.id = r.order_id
		WHERE r.facility_id = $1 AND r.id = $2`, facilityID, id).Scan(&orderID, &visitID)
	if errors.Is(err, pgx.ErrNoRows) {
		return saved, domain.ErrNotFound
	}
	if err != nil {
		return saved, err
	}
	if visitID != nil {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "lab-visit:"+*visitID); err != nil {
			return saved, err
		}
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT wait_for_visit FROM lab_orders WHERE facility_id = $1 AND id = $2 FOR UPDATE`, facilityID, orderID).Scan(&held); err != nil {
		return saved, err
	}
	var status, prevFlag string
	var reviewed bool
	err = tx.QueryRow(ctx, `SELECT status, COALESCE(flag, ''), reviewed_at IS NOT NULL FROM lab_results WHERE facility_id = $1 AND id = $2 FOR UPDATE`,
		facilityID, id).Scan(&status, &prevFlag, &reviewed)
	if err != nil {
		return saved, err
	}
	switch {
	case status == domain.ItemCancelled:
		return saved, domain.ErrResultCancelled
	case reviewed:
		return saved, domain.ErrAlreadyReviewed
	}
	saved.WasResulted, saved.PrevFlag = status == domain.ItemResulted, prevFlag

	if in.Values == nil {
		in.Values = []domain.Value{} // a JSON array, never null
	}
	values, err := json.Marshal(in.Values)
	if err != nil {
		return saved, err
	}
	var flag, file any
	if in.Flag != "" {
		flag = in.Flag
	}
	if in.FileID != "" {
		file = in.FileID
	}
	at := in.At.UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE lab_results SET status = 'resulted', result_values = $3, flag = $4, lab_comment = $5, result_file_id = $6,
		       entered_by = $7, entered_at = $8, resulted_at = $8,
		       collected_at = CASE WHEN $9::boolean THEN COALESCE(collected_at, $8) ELSE collected_at END
		WHERE facility_id = $1 AND id = $2`,
		facilityID, id, values, flag, in.Comment, file, in.EnteredBy, at, in.SetCollect); err != nil {
		return saved, err
	}
	// The order is completed when no test of it is still waiting (cancelled tests do not wait).
	if _, err := tx.Exec(ctx, `
		UPDATE lab_orders SET status = 'completed'
		WHERE facility_id = $1 AND id = $2 AND status = 'open'
		  AND NOT EXISTS (SELECT 1 FROM lab_results WHERE order_id = $2 AND status IN ('waiting_for_sample', 'sent_external'))`,
		facilityID, orderID); err != nil {
		return saved, err
	}
	if held && visitID != nil {
		var pending int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM lab_results r JOIN lab_orders o ON o.id = r.order_id
			WHERE o.facility_id = $1 AND o.appointment_id = $2 AND o.wait_for_visit AND o.status <> 'cancelled'
			  AND r.status IN ('waiting_for_sample', 'sent_external')`, facilityID, *visitID).Scan(&pending); err != nil {
			return saved, err
		}
		saved.LastHeld = pending == 0
	}
	return saved, tx.Commit(ctx)
}

// ReviewResult marks a resulted result reviewed in one statement; it explains a refusal afterwards.
func (s *Postgres) ReviewResult(ctx context.Context, facilityID, id, reviewerID, interpretation string, at time.Time) (domain.Result, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Result{}, domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE lab_results SET reviewed_by = $3, reviewed_at = $4, interpretation = $5
		WHERE facility_id = $1 AND id = $2 AND status = 'resulted' AND reviewed_at IS NULL`, facilityID, id, reviewerID, at.UTC(), interpretation)
	if err != nil {
		return domain.Result{}, err
	}
	if tag.RowsAffected() == 0 {
		var status string
		var reviewed bool
		err := s.pool.QueryRow(ctx, `SELECT status, reviewed_at IS NOT NULL FROM lab_results WHERE facility_id = $1 AND id = $2`, facilityID, id).Scan(&status, &reviewed)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return domain.Result{}, domain.ErrNotFound
		case err != nil:
			return domain.Result{}, err
		case reviewed:
			return domain.Result{}, domain.ErrAlreadyReviewed
		case status == domain.ItemCancelled:
			return domain.Result{}, domain.ErrResultCancelled
		default:
			return domain.Result{}, domain.ErrResultPending
		}
	}
	return s.GetResult(ctx, facilityID, id)
}

// PatientValues unnests the stored value snapshots of the patient's resulted tests.
func (s *Postgres) PatientValues(ctx context.Context, facilityID, patientID string, q domain.ValueQuery) ([]domain.ValuePoint, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	const cols = `to_char(r.resulted_at AT TIME ZONE f.timezone, 'YYYY-MM-DD') AS day, v->>'analyte_code' AS code, v->>'name' AS name,
		(v->>'value')::float8 AS value, COALESCE(v->>'unit', '') AS unit, (v->>'ref_low')::float8 AS ref_low,
		(v->>'ref_high')::float8 AS ref_high, v->>'flag' AS flag, r.id::text AS result_id, r.resulted_at AS at`
	const from = `
		FROM lab_results r JOIN facilities f ON f.id = r.facility_id, jsonb_array_elements(r.result_values) v
		WHERE r.facility_id = $1 AND r.patient_id = $2 AND r.status = 'resulted'
		  AND ($3::text = '' OR v->>'analyte_code' = $3)
		  AND ($4::text = '' OR r.resulted_at >= ($4::date)::timestamp AT TIME ZONE f.timezone)
		  AND ($5::text = '' OR r.resulted_at < (($5::date) + 1)::timestamp AT TIME ZONE f.timezone)`
	var query string
	if q.Latest {
		// One newest point per analyte, by analyte code.
		query = `SELECT day, code, name, value, unit, ref_low, ref_high, flag, result_id FROM (
			SELECT DISTINCT ON (v->>'analyte_code') ` + cols + from + `
			ORDER BY v->>'analyte_code', r.resulted_at DESC, r.id DESC) latest ORDER BY code LIMIT $6`
	} else {
		// The newest Limit points, returned oldest first.
		query = `SELECT day, code, name, value, unit, ref_low, ref_high, flag, result_id FROM (
			SELECT ` + cols + from + ` ORDER BY r.resulted_at DESC, r.id DESC LIMIT $6) newest ORDER BY at, result_id`
	}
	rows, err := s.pool.Query(ctx, query, facilityID, patientID, q.Code, q.From, q.To, q.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ValuePoint{}
	for rows.Next() {
		var p domain.ValuePoint
		if err := rows.Scan(&p.Date, &p.AnalyteCode, &p.Name, &p.Value, &p.Unit, &p.RefLow, &p.RefHigh, &p.Flag, &p.ResultID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PendingForPatient counts the patient's tests that wait for a sample or an outside lab.
func (s *Postgres) PendingForPatient(ctx context.Context, facilityID, patientID string) (int, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return 0, nil
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)::int FROM lab_results WHERE facility_id = $1 AND patient_id = $2 AND status IN ('waiting_for_sample', 'sent_external')`,
		facilityID, patientID).Scan(&n)
	return n, err
}
