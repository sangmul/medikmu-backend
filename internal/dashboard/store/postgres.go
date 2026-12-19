// Package store reads the dashboard numbers from Postgres. Read-only; every query filters by facility_id.
package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/dashboard/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// A visit that counts: not an open block, not cancelled and not a no-show.
const counted = `kind <> 'open' AND status NOT IN ('cancelled', 'no_show')`

// Facility reads the name, kind and time zone.
func (s *Postgres) Facility(ctx context.Context, id string) (domain.Facility, error) {
	var f domain.Facility
	err := s.pool.QueryRow(ctx, `SELECT name, kind, timezone FROM facilities WHERE id = $1`, id).Scan(&f.Name, &f.Kind, &f.Timezone)
	if err != nil {
		return f, fmt.Errorf("dashboard facility: %w", err)
	}
	return f, nil
}

// IsDoctor reports whether the user is a doctor of the facility.
func (s *Postgres) IsDoctor(ctx context.Context, facilityID, userID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM memberships WHERE facility_id = $1 AND user_id = $2 AND role = 'doctor')`, facilityID, userID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("dashboard doctor lookup: %w", err)
	}
	return ok, nil
}

// Doctor gathers the numbers of one doctor's home screen.
func (s *Postgres) Doctor(ctx context.Context, fac, doc string, w domain.Window) (domain.DoctorStats, error) {
	var st domain.DoctorStats
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'done') FROM appointments
		WHERE facility_id = $1 AND doctor_user_id = $2 AND starts_at >= $3 AND starts_at < $4 AND `+counted, fac, doc, w.From, w.To).
		Scan(&st.PatientsToday, &st.Seen); err != nil {
		return st, fmt.Errorf("dashboard doctor counts: %w", err)
	}
	var n domain.NextPatient
	err := s.pool.QueryRow(ctx, `SELECT a.id::text, COALESCE(p.full_name, a.requested_patient->>'full_name', ''), a.starts_at, a.status
		FROM appointments a LEFT JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
		WHERE a.facility_id = $1 AND a.doctor_user_id = $2 AND a.starts_at >= $3 AND a.starts_at < $4 AND a.kind <> 'open'
		  AND a.status IN ('back_from_lab', 'waiting', 'booked')
		ORDER BY (a.status = 'back_from_lab') DESC, a.starts_at, a.id LIMIT 1`, fac, doc, w.From, w.To).Scan(&n.VisitID, &n.PatientName, &n.StartsAt, &n.Status)
	switch {
	case err == nil:
		st.Next = &n
	case !errors.Is(err, pgx.ErrNoRows):
		return st, fmt.Errorf("dashboard next patient: %w", err)
	}
	err = s.pool.QueryRow(ctx, `SELECT id::text FROM appointments WHERE facility_id = $1 AND doctor_user_id = $2 AND status = 'in_room'
		AND starts_at >= $3 AND starts_at < $4 ORDER BY in_room_at DESC NULLS LAST LIMIT 1`, fac, doc, w.From, w.To).Scan(&st.InRoomVisitID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, fmt.Errorf("dashboard in room: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE r.flag = 'abnormal')
		FROM lab_results r JOIN lab_orders o ON o.id = r.order_id AND o.facility_id = r.facility_id
		WHERE r.facility_id = $1 AND o.ordered_by = $2 AND r.status = 'resulted' AND r.reviewed_at IS NULL`, fac, doc).Scan(&st.LabTotal, &st.LabAbnormal); err != nil {
		return st, fmt.Errorf("dashboard lab to review: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE created_at < $3) FROM encounters
		WHERE facility_id = $1 AND doctor_user_id = $2 AND status = 'draft'`, fac, doc, w.From).Scan(&st.NotesTotal, &st.NotesOlderToday); err != nil {
		return st, fmt.Errorf("dashboard notes to sign: %w", err)
	}
	// The week: Monday to Saturday around the date.
	day, _ := time.ParseInLocation("2006-01-02", w.Date, w.Loc)
	monday := day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	rows, err := s.pool.Query(ctx, `SELECT to_char(starts_at AT TIME ZONE $5, 'YYYY-MM-DD'), count(*) FROM appointments
		WHERE facility_id = $1 AND doctor_user_id = $2 AND starts_at >= $3 AND starts_at < $4 AND `+counted+` GROUP BY 1`, fac, doc, monday, monday.AddDate(0, 0, 6), w.Loc.String())
	if err != nil {
		return st, fmt.Errorf("dashboard week: %w", err)
	}
	counts := map[string]int{}
	for rows.Next() {
		var d string
		var c int
		if err := rows.Scan(&d, &c); err != nil {
			rows.Close()
			return st, fmt.Errorf("dashboard week: %w", err)
		}
		counts[d] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("dashboard week: %w", err)
	}
	for i := 0; i < 6; i++ {
		d := monday.AddDate(0, 0, i).Format("2006-01-02")
		st.Week = append(st.Week, domain.DayCount{Date: d, Count: counts[d]})
	}
	// Top diagnoses of the calendar month: what this doctor added and has not removed.
	ms := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, w.Loc)
	rows, err = s.pool.Query(ctx, `SELECT COALESCE(max(code), ''), max(title), count(*) FROM diagnoses
		WHERE facility_id = $1 AND added_by = $2 AND removed_at IS NULL AND created_at >= $3 AND created_at < $4
		GROUP BY COALESCE(code, 'title:' || title) ORDER BY count(*) DESC, 1, 2 LIMIT 5`, fac, doc, ms, ms.AddDate(0, 1, 0))
	if err != nil {
		return st, fmt.Errorf("dashboard diagnoses: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d domain.DiagnosisCount
		if err := rows.Scan(&d.Code, &d.Title, &d.Count); err != nil {
			return st, fmt.Errorf("dashboard diagnoses: %w", err)
		}
		st.TopDiagnoses = append(st.TopDiagnoses, d)
	}
	return st, rows.Err()
}

// Queue gathers the numbers of the front desk and nurse view. lab adds the lab worklist (nurses); front desk gets zeros.
func (s *Postgres) Queue(ctx context.Context, fac string, w domain.Window, lab bool) (domain.QueueStats, error) {
	var st domain.QueueStats
	err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'booked'), count(*) FILTER (WHERE status = 'waiting'),
			count(*) FILTER (WHERE status = 'at_lab'), count(*) FILTER (WHERE status = 'done'),
			count(*) FILTER (WHERE status IN ('waiting', 'back_from_lab')
				AND NOT EXISTS (SELECT 1 FROM visit_vitals v WHERE v.facility_id = a.facility_id AND v.appointment_id = a.id))
		FROM appointments a WHERE facility_id = $1 AND starts_at >= $2 AND starts_at < $3 AND kind <> 'open'`, fac, w.From, w.To).
		Scan(&st.StillToArrive, &st.Waiting, &st.AtLab, &st.SeenToday, &st.VitalsNeeded)
	if err != nil {
		return st, fmt.Errorf("dashboard queue: %w", err)
	}
	if !lab {
		return st, nil
	}
	err = s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE o.priority = 'urgent'), count(*) FILTER (WHERE o.wait_for_visit)
		FROM lab_results r JOIN lab_orders o ON o.id = r.order_id AND o.facility_id = r.facility_id
		WHERE r.facility_id = $1 AND r.status = 'waiting_for_sample' AND o.status = 'open'`, fac).Scan(&st.LabPending, &st.LabUrgent, &st.LabPatientWaiting)
	if err != nil {
		return st, fmt.Errorf("dashboard lab worklist: %w", err)
	}
	return st, nil
}

// Visits counts the patients who checked in during the window.
func (s *Postgres) Visits(ctx context.Context, fac string, w domain.Window) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE facility_id = $1 AND checked_in_at >= $2 AND checked_in_at < $3 AND `+counted, fac, w.From, w.To).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("dashboard visits: %w", err)
	}
	return n, nil
}

// Clinic gathers the numbers of the manager view that this module computes itself.
func (s *Postgres) Clinic(ctx context.Context, fac string, w domain.Window) (domain.ClinicStats, error) {
	var st domain.ClinicStats
	var err error
	if st.Visits, err = s.Visits(ctx, fac, w); err != nil {
		return st, err
	}
	var avg *float64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'waiting'),
			avg(extract(epoch FROM in_room_at - checked_in_at) / 60) FILTER (WHERE in_room_at IS NOT NULL AND checked_in_at IS NOT NULL AND checked_in_at >= $2 AND checked_in_at < $3)
		FROM appointments WHERE facility_id = $1 AND starts_at >= $2 AND starts_at < $3 AND kind <> 'open'`, fac, w.From, w.To).Scan(&st.WaitingNow, &avg); err != nil {
		return st, fmt.Errorf("dashboard clinic: %w", err)
	}
	if avg != nil {
		v := int(math.Round(*avg))
		st.AvgWait = &v
	}
	rows, err := s.pool.Query(ctx, `SELECT extract(hour FROM checked_in_at AT TIME ZONE $4)::int, count(*) FROM appointments
		WHERE facility_id = $1 AND checked_in_at >= $2 AND checked_in_at < $3 AND `+counted+` GROUP BY 1 ORDER BY 1`, fac, w.From, w.To, w.Loc.String())
	if err != nil {
		return st, fmt.Errorf("dashboard by hour: %w", err)
	}
	for rows.Next() {
		var d domain.DayCount
		var h int
		if err := rows.Scan(&h, &d.Count); err != nil {
			rows.Close()
			return st, fmt.Errorf("dashboard by hour: %w", err)
		}
		d.Date = fmt.Sprint(h)
		st.ByHour = append(st.ByHour, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	rows, err = s.pool.Query(ctx, `SELECT COALESCE(dp.specialty, 'general_practice'), count(*) FROM appointments a
		LEFT JOIN doctor_profiles dp ON dp.facility_id = a.facility_id AND dp.user_id = a.doctor_user_id
		WHERE a.facility_id = $1 AND a.status = 'waiting' AND a.starts_at >= $2 AND a.starts_at < $3 AND a.kind <> 'open' GROUP BY 1 ORDER BY 1`, fac, w.From, w.To)
	if err != nil {
		return st, fmt.Errorf("dashboard waiting by service: %w", err)
	}
	for rows.Next() {
		var g domain.WaitingGroup
		if err := rows.Scan(&g.Specialty, &g.Waiting); err != nil {
			rows.Close()
			return st, fmt.Errorf("dashboard waiting by service: %w", err)
		}
		st.WaitingBySpecialty = append(st.WaitingBySpecialty, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	local := w.Now.In(w.Loc)
	rows, err = s.pool.Query(ctx, `
		SELECT u.id::text, u.full_name, COALESCE(dp.specialty, 'general_practice'),
		  EXISTS (SELECT 1 FROM doctor_hours h WHERE h.facility_id = m.facility_id AND h.user_id = m.user_id AND h.weekday = $2),
		  EXISTS (SELECT 1 FROM doctor_leaves l WHERE l.facility_id = m.facility_id AND l.user_id = m.user_id AND $3::date BETWEEN l.from_date AND l.to_date),
		  EXISTS (SELECT 1 FROM doctor_hours h WHERE h.facility_id = m.facility_id AND h.user_id = m.user_id AND h.weekday = $2 AND h.start_time <= $4::time AND h.end_time > $4::time),
		  COALESCE((SELECT min(h.start_time) <= $4::time AND max(h.end_time) > $4::time FROM doctor_hours h WHERE h.facility_id = m.facility_id AND h.user_id = m.user_id AND h.weekday = $2), false),
		  EXISTS (SELECT 1 FROM appointments a WHERE a.facility_id = m.facility_id AND a.doctor_user_id = m.user_id AND a.status = 'in_room' AND a.starts_at >= $5 AND a.starts_at < $6),
		  COALESCE((SELECT sum(extract(epoch FROM h.end_time - h.start_time) / 60) FROM doctor_hours h WHERE h.facility_id = m.facility_id AND h.user_id = m.user_id AND h.weekday = $2), 0)::int,
		  COALESCE((SELECT sum(a.minutes) FROM appointments a WHERE a.facility_id = m.facility_id AND a.doctor_user_id = m.user_id AND a.starts_at >= $5 AND a.starts_at < $6 AND a.`+counted+`), 0)::int
		FROM memberships m JOIN users u ON u.id = m.user_id
		LEFT JOIN doctor_profiles dp ON dp.facility_id = m.facility_id AND dp.user_id = m.user_id
		WHERE m.facility_id = $1 AND m.role = 'doctor' ORDER BY u.full_name, u.id`,
		fac, int(local.Weekday()), w.Date, local.Format("15:04:05"), w.From, w.To)
	if err != nil {
		return st, fmt.Errorf("dashboard doctors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d domain.DoctorDay
		var inSpan bool
		if err := rows.Scan(&d.UserID, &d.FullName, &d.Specialty, &d.HasHours, &d.OnLeave, &d.InHours, &inSpan, &d.InRoom, &d.WorkMinutes, &d.BookedMinutes); err != nil {
			return st, fmt.Errorf("dashboard doctors: %w", err)
		}
		d.InGap = inSpan && !d.InHours
		st.Doctors = append(st.Doctors, d)
	}
	return st, rows.Err()
}

// Pharmacy counts the prescriptions addressed to the caller's pharmacy, by stage.
func (s *Postgres) Pharmacy(ctx context.Context, fac string, w domain.Window) (domain.PharmacyStats, error) {
	var st domain.PharmacyStats
	err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'sent_to_pharmacy'), count(*) FILTER (WHERE status = 'preparing'),
			count(*) FILTER (WHERE status = 'ready_for_pickup'), count(*) FILTER (WHERE status = 'collected' AND collected_at >= $2 AND collected_at < $3)
		FROM prescriptions WHERE pharmacy_facility_id = $1`, fac, w.From, w.To).Scan(&st.ToVerify, &st.Preparing, &st.Ready, &st.CollectedToday)
	if err != nil {
		return st, fmt.Errorf("dashboard pharmacy: %w", err)
	}
	return st, nil
}

// Lab summarises the laboratory of the facility for the hospital view: patients with an order today and the average minutes
// from the order's result row being created to its result.
func (s *Postgres) Lab(ctx context.Context, fac string, w domain.Window) (domain.LabDay, error) {
	var st domain.LabDay
	var avg *float64
	err := s.pool.QueryRow(ctx, `SELECT (SELECT count(DISTINCT patient_id) FROM lab_orders WHERE facility_id = $1 AND ordered_at >= $2 AND ordered_at < $3 AND status <> 'cancelled'),
			(SELECT avg(extract(epoch FROM resulted_at - created_at) / 60) FROM lab_results WHERE facility_id = $1 AND status = 'resulted' AND resulted_at >= $2 AND resulted_at < $3)`,
		fac, w.From, w.To).Scan(&st.Patients, &avg)
	if err != nil {
		return st, fmt.Errorf("dashboard lab: %w", err)
	}
	if avg != nil {
		v := int(math.Round(*avg))
		st.AvgWait = &v
	}
	return st, nil
}
