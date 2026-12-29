package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

var _ domain.DischargeStore = (*Postgres)(nil)

const dischargeCols = `diagnosis, condition, done, advice, home_meds, follow_up_at, COALESCE(follow_up_doctor_user_id::text, ''), COALESCE(follow_up_doctor_name, ''), COALESCE(follow_up_note, ''),
	signed_at, COALESCE(signed_by, ''), meds_prepared_at, COALESCE(meds_prepared_by, ''), explained_at, COALESCE(explained_by, ''), belongings_at, COALESCE(belongings_by, ''), left_at, COALESCE(left_by, '')`

type homeMedJSON struct {
	Name        string `json:"name"`
	Instruction string `json:"instruction"`
	Qty         string `json:"qty"`
}

func scanFile(r pgx.Row) (domain.DischargeFile, error) {
	f := domain.DischargeFile{Exists: true}
	var meds []byte
	var fuAt, signedAt, medsAt, expAt, belAt, leftAt *time.Time
	var fuDoc, fuDoctor, fuNote, signedBy, medsBy, expBy, belBy, leftBy string
	if err := r.Scan(&f.Diagnosis, &f.Condition, &f.Done, &f.Advice, &meds, &fuAt, &fuDoc, &fuDoctor, &fuNote, &signedAt, &signedBy, &medsAt, &medsBy, &expAt, &expBy, &belAt, &belBy, &leftAt, &leftBy); err != nil {
		return domain.DischargeFile{}, err
	}
	var raw []homeMedJSON
	if err := json.Unmarshal(meds, &raw); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("home meds: %w", err)
	}
	f.HomeMeds = make([]domain.HomeMed, len(raw))
	for i, m := range raw {
		f.HomeMeds[i] = domain.HomeMed{Name: m.Name, Instruction: m.Instruction, Qty: m.Qty}
	}
	if fuAt != nil {
		f.FollowUp = &domain.FollowUp{At: *fuAt, DoctorID: fuDoc, Doctor: fuDoctor, Note: fuNote}
	}
	stamp := func(at *time.Time, by string) *domain.Stamp {
		if at == nil {
			return nil
		}
		return &domain.Stamp{At: *at, By: by}
	}
	f.Signed, f.MedsPrepared, f.Explained, f.Belongings, f.Left = stamp(signedAt, signedBy), stamp(medsAt, medsBy), stamp(expAt, expBy), stamp(belAt, belBy), stamp(leftAt, leftBy)
	return f, nil
}

// Discharge returns the discharge file (Exists false when none was saved).
func (s *Postgres) Discharge(ctx context.Context, facilityID, id string) (domain.DischargeFile, error) {
	if _, err := s.Get(ctx, facilityID, id); err != nil {
		return domain.DischargeFile{}, err
	}
	f, err := scanFile(s.pool.QueryRow(ctx, `SELECT `+dischargeCols+` FROM admission_discharge WHERE admission_id = $1::uuid AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.DischargeFile{HomeMeds: []domain.HomeMed{}}, nil
	}
	if err != nil {
		return domain.DischargeFile{}, fmt.Errorf("discharge file: %w", err)
	}
	return f, nil
}

// lockFile ensures the file row exists and returns it locked. The admission is already locked by the caller.
func lockFile(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.DischargeFile, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO admission_discharge (admission_id, facility_id) VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING`, id, facilityID); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("init discharge file: %w", err)
	}
	f, err := scanFile(tx.QueryRow(ctx, `SELECT `+dischargeCols+` FROM admission_discharge WHERE admission_id = $1::uuid AND facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if err != nil {
		return domain.DischargeFile{}, fmt.Errorf("lock discharge file: %w", err)
	}
	return f, nil
}

func marshalMeds(meds []domain.HomeMed) ([]byte, error) {
	raw := make([]homeMedJSON, len(meds))
	for i, m := range meds {
		raw[i] = homeMedJSON{Name: m.Name, Instruction: m.Instruction, Qty: m.Qty}
	}
	return json.Marshal(raw)
}

// SaveDischarge writes the summary. After signing the text is locked; the quantities may still be set (by pharmacy and nursing).
func (s *Postgres) SaveDischarge(ctx context.Context, facilityID, id string, in domain.DischargeSave, now time.Time) (domain.DischargeFile, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DischargeFile{}, fmt.Errorf("save discharge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.DischargeFile{}, err
	}
	f, err := lockFile(ctx, tx, facilityID, id)
	if err != nil {
		return domain.DischargeFile{}, err
	}
	if in.QtyOnly {
		if in.HomeMeds == nil || len(*in.HomeMeds) != len(f.HomeMeds) {
			return domain.DischargeFile{}, &domain.ValidationError{Fields: map[string]string{"home_meds": "hanya jumlah obat yang dapat diubah"}}
		}
		for i, m := range *in.HomeMeds {
			if m.Name != f.HomeMeds[i].Name || m.Instruction != f.HomeMeds[i].Instruction {
				return domain.DischargeFile{}, &domain.ValidationError{Fields: map[string]string{"home_meds": "hanya jumlah obat yang dapat diubah"}}
			}
			f.HomeMeds[i].Qty = m.Qty
		}
	} else {
		if f.Signed != nil {
			changed := (in.Diagnosis != nil && *in.Diagnosis != f.Diagnosis) || (in.Condition != nil && *in.Condition != f.Condition) ||
				(in.Done != nil && *in.Done != f.Done) || (in.Advice != nil && *in.Advice != f.Advice)
			if in.HomeMeds != nil {
				if len(*in.HomeMeds) != len(f.HomeMeds) {
					changed = true
				} else {
					for i, m := range *in.HomeMeds {
						if m.Name != f.HomeMeds[i].Name || m.Instruction != f.HomeMeds[i].Instruction {
							changed = true
						}
					}
				}
			}
			if changed {
				return domain.DischargeFile{}, domain.ErrSummarySigned
			}
		}
		if in.Diagnosis != nil {
			f.Diagnosis = *in.Diagnosis
		}
		if in.Condition != nil {
			f.Condition = *in.Condition
		}
		if in.Done != nil {
			f.Done = *in.Done
		}
		if in.Advice != nil {
			f.Advice = *in.Advice
		}
		if in.HomeMeds != nil {
			f.HomeMeds = *in.HomeMeds
		}
	}
	meds, err := marshalMeds(f.HomeMeds)
	if err != nil {
		return domain.DischargeFile{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE admission_discharge SET diagnosis = $3, condition = $4, done = $5, advice = $6, home_meds = $7, updated_at = $8 WHERE admission_id = $1::uuid AND facility_id = $2::uuid`,
		id, facilityID, f.Diagnosis, f.Condition, f.Done, f.Advice, meds, now); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("update discharge file: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("commit discharge: %w", err)
	}
	return f, nil
}

// SignDischarge signs the summary once every text field is filled.
func (s *Postgres) SignDischarge(ctx context.Context, facilityID, id, byName string, now time.Time) (domain.DischargeFile, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DischargeFile{}, fmt.Errorf("sign discharge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.DischargeFile{}, err
	}
	f, err := lockFile(ctx, tx, facilityID, id)
	if err != nil {
		return domain.DischargeFile{}, err
	}
	if f.Signed != nil {
		return domain.DischargeFile{}, domain.ErrAlreadySigned
	}
	if field := f.SummaryField(); field != "" {
		return domain.DischargeFile{}, &domain.DischargeIncompleteError{Field: field}
	}
	if _, err := tx.Exec(ctx, `UPDATE admission_discharge SET signed_at = $3, signed_by = $4, updated_at = $3 WHERE admission_id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, now, byName); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("sign: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, "Discharge summary signed.", now); err != nil {
		return domain.DischargeFile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("commit sign: %w", err)
	}
	f.Signed = &domain.Stamp{At: now, By: byName}
	return f, nil
}

// TickStep ticks or unticks meds_prepared, explained or belongings under the order rules.
func (s *Postgres) TickStep(ctx context.Context, facilityID, id, step string, on bool, byName string, now time.Time) (domain.DischargeFile, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DischargeFile{}, fmt.Errorf("tick step: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.DischargeFile{}, err
	}
	f, err := lockFile(ctx, tx, facilityID, id)
	if err != nil {
		return domain.DischargeFile{}, err
	}
	var stamp *domain.Stamp
	if on {
		stamp = &domain.Stamp{At: now, By: byName}
	}
	events := []string{}
	switch step {
	case domain.StepMedsPrepared:
		if on && f.Signed == nil {
			return domain.DischargeFile{}, domain.ErrSummaryNotSigned
		}
		f.MedsPrepared = stamp
		if !on && f.Explained != nil {
			f.Explained = nil // the explanation is about the prepared medicines
			events = append(events, "Undone: "+domain.StepLabel(domain.StepExplained)+".")
		}
	case domain.StepExplained:
		if on && f.Signed == nil {
			return domain.DischargeFile{}, domain.ErrSummaryNotSigned
		}
		if on && f.MedsPrepared == nil {
			return domain.DischargeFile{}, domain.ErrMedsNotPrepared
		}
		f.Explained = stamp
	case domain.StepBelongings:
		f.Belongings = stamp
	default:
		return domain.DischargeFile{}, &domain.ValidationError{Fields: map[string]string{"step": "tidak dikenal"}}
	}
	text := domain.StepLabel(step) + "."
	if !on {
		text = "Undone: " + text
	}
	events = append([]string{text}, events...)
	if _, err := tx.Exec(ctx, `UPDATE admission_discharge SET meds_prepared_at = $3, meds_prepared_by = $4, explained_at = $5, explained_by = $6, belongings_at = $7, belongings_by = $8, updated_at = $9
		WHERE admission_id = $1::uuid AND facility_id = $2::uuid`, id, facilityID,
		atOf(f.MedsPrepared), byOf(f.MedsPrepared), atOf(f.Explained), byOf(f.Explained), atOf(f.Belongings), byOf(f.Belongings), now); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("update steps: %w", err)
	}
	for _, e := range events {
		if err := addEvent(ctx, tx, facilityID, id, byName, e, now); err != nil {
			return domain.DischargeFile{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("commit step: %w", err)
	}
	return f, nil
}

func atOf(s *domain.Stamp) *time.Time {
	if s == nil {
		return nil
	}
	return &s.At
}

func byOf(s *domain.Stamp) *string {
	if s == nil {
		return nil
	}
	return &s.By
}

// SetFollowUp stores the control visit.
func (s *Postgres) SetFollowUp(ctx context.Context, facilityID, id string, fu domain.FollowUp, byName string, now time.Time) (domain.DischargeFile, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DischargeFile{}, fmt.Errorf("follow-up: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.DischargeFile{}, err
	}
	f, err := lockFile(ctx, tx, facilityID, id)
	if err != nil {
		return domain.DischargeFile{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE admission_discharge SET follow_up_at = $3, follow_up_doctor_user_id = $4::uuid, follow_up_doctor_name = $5, follow_up_note = NULLIF($6, ''), updated_at = $7
		WHERE admission_id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, fu.At, fu.DoctorID, fu.Doctor, fu.Note, now); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("update follow-up: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, "Control visit booked.", now); err != nil {
		return domain.DischargeFile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DischargeFile{}, fmt.Errorf("commit follow-up: %w", err)
	}
	f.FollowUp = &fu
	return f, nil
}

// Leave closes the stay: the checklist is re-checked under the row lock, then the admission, the bed, the file and the timeline change in one transaction.
func (s *Postgres) Leave(ctx context.Context, facilityID, id, byName string, billSettled bool, loc *time.Location, now time.Time) (domain.Admission, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Admission{}, fmt.Errorf("leave: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := facilityLock(ctx, tx, facilityID); err != nil {
		return domain.Admission{}, err
	}
	adm, err := lockAdmitted(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Admission{}, err
	}
	f, err := lockFile(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Admission{}, err
	}
	if blockers := domain.Blockers(domain.Checklist(f, billSettled, loc)); len(blockers) > 0 {
		return domain.Admission{}, &domain.DischargeBlockedError{Blockers: blockers}
	}
	note := domain.LeaveNote(f, loc)
	if _, err := tx.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = $3, discharge_note = $4, discharge_today = false WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, now, note); err != nil {
		return domain.Admission{}, fmt.Errorf("close admission: %w", err)
	}
	if adm.BedID != "" {
		if _, err := tx.Exec(ctx, `UPDATE beds SET status = 'cleaning', reason = NULL, status_since = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, adm.BedID, facilityID, now); err != nil {
			return domain.Admission{}, fmt.Errorf("release bed: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE admission_discharge SET left_at = $3, left_by = $4, updated_at = $3 WHERE admission_id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, now, byName); err != nil {
		return domain.Admission{}, fmt.Errorf("stamp file: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, "Patient left. "+note, now); err != nil {
		return domain.Admission{}, err
	}
	out, err := scanAdm(tx.QueryRow(ctx, `SELECT `+admCols+` FROM admissions WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID))
	if err != nil {
		return domain.Admission{}, fmt.Errorf("reread admission: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Admission{}, fmt.Errorf("commit leave: %w", err)
	}
	return out, nil
}

// SetChargedDays raises charged_days (it never goes down).
func (s *Postgres) SetChargedDays(ctx context.Context, facilityID, id string, days int) error {
	if _, err := s.pool.Exec(ctx, `UPDATE admissions SET charged_days = GREATEST(charged_days, $3) WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, days); err != nil {
		return fmt.Errorf("set charged days: %w", err)
	}
	return nil
}
