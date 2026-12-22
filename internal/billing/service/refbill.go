package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// RefBill is what a module needs to open a bill for something that is not an appointment: an admission (inpatient) or an ER case. The
// bill is keyed by RefID (unique per facility) and typed by RefType. The cashier sees and pays it like any bill.
type RefBill struct {
	RefType     string // domain.RefAdmission or domain.RefERCase
	RefID       string
	PatientID   string // empty for a patient who is not registered
	PatientName string
	AgeLabel    string
	DoctorID    string
	DoctorName  string
	Date        string // YYYY-MM-DD, the bill date
	BPJS        bool
}

// RefLine is one charge a module adds to a bill it opened. Kind is any bill line kind. SourceModule and SourceID make a repeat add
// nothing; leave both empty for a manual charge.
type RefLine struct {
	Kind, Label, Ref, Date, SourceModule, SourceID string
	Amount                                         int64
	Covered                                        bool
}

// OpenRef returns the bill of the thing, opening it when it has none. The module has authorized the work; a is the actor for the audit.
func (s *Service) OpenRef(ctx context.Context, a authctx.Principal, r RefBill) (domain.Bill, error) {
	if r.RefType != domain.RefAdmission && r.RefType != domain.RefERCase {
		return domain.Bill{}, &domain.ValidationError{Fields: map[string]string{"ref_type": "must be admission or er_case"}}
	}
	if !uuidRe.MatchString(r.RefID) || !uuidRe.MatchString(r.DoctorID) || (r.PatientID != "" && !uuidRe.MatchString(r.PatientID)) {
		return domain.Bill{}, &domain.ValidationError{Fields: map[string]string{"ref": "must be valid ids"}}
	}
	b, created, err := s.store.Open(ctx, a.FacilityID, domain.NewBill{VisitID: r.RefID, RefType: r.RefType, PatientID: r.PatientID, PatientName: r.PatientName,
		AgeLabel: r.AgeLabel, DoctorID: r.DoctorID, DoctorName: r.DoctorName, Date: r.Date, CreatedBy: a.UserID, BPJS: r.BPJS})
	if err != nil {
		return domain.Bill{}, err
	}
	if created {
		if err := s.rec(ctx, a, "bill.open", b, map[string]any{"ref_type": r.RefType, "ref_id": r.RefID}); err != nil {
			return domain.Bill{}, err
		}
	}
	return b, nil
}

// ByRef returns the bill of an admission or ER case (domain.ErrBillNotFound when none was opened).
func (s *Service) ByRef(ctx context.Context, facilityID, refID string) (domain.Bill, error) {
	if !uuidRe.MatchString(refID) {
		return domain.Bill{}, domain.ErrBillNotFound
	}
	return s.store.ByVisit(ctx, facilityID, refID)
}

// ChargeRef adds lines to the open bill and reports how many were new (a repeat of a (module, source id) adds nothing). A paid bill
// answers domain.ErrAlreadyPaid.
func (s *Service) ChargeRef(ctx context.Context, a authctx.Principal, billID string, lines []RefLine) (domain.Bill, int, error) {
	out, err := s.store.Get(ctx, a.FacilityID, billID)
	if err != nil {
		return domain.Bill{}, 0, err
	}
	added, prev := 0, len(out.Lines)
	for _, l := range lines {
		if l.Amount < 0 || l.Amount > domain.MaxAmount || len([]rune(l.Label)) < domain.MinLabel || len([]rune(l.Label)) > domain.MaxLabel {
			return domain.Bill{}, added, &domain.ValidationError{Fields: map[string]string{"line": "invalid label or amount"}}
		}
		if (l.SourceModule == "") != (l.SourceID == "") {
			return domain.Bill{}, added, &domain.ValidationError{Fields: map[string]string{"line": "source needs both module and id"}}
		}
		b, err := s.store.AddLine(ctx, a.FacilityID, billID, domain.Line{Kind: l.Kind, Label: l.Label, Amount: l.Amount, Covered: l.Covered, Ref: l.Ref, Date: l.Date,
			SourceModule: l.SourceModule, SourceID: l.SourceID})
		if err != nil {
			return domain.Bill{}, added, err
		}
		if len(b.Lines) > prev {
			added++
		}
		prev, out = len(b.Lines), b
	}
	if added > 0 {
		if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "bill.line.add", Resource: "bill", ResourceID: billID,
			PatientID: out.PatientID, Metadata: map[string]any{"count": added, "ref_type": out.RefType}}); err != nil {
			return domain.Bill{}, added, fmt.Errorf("audit bill.line.add: %w", err)
		}
	}
	return out, added, nil
}

// RemoveRefLine removes a line that a module added to a bill it opened, whatever its kind (a medicine given by mistake and voided). Only a
// line carrying the module's own source marker can go; ErrAlreadyPaid when the bill is paid. The module has authorized the work.
func (s *Service) RemoveRefLine(ctx context.Context, a authctx.Principal, billID, lineID, sourceModule string) (domain.Bill, error) {
	if !uuidRe.MatchString(billID) || !uuidRe.MatchString(lineID) {
		return domain.Bill{}, domain.ErrLineNotFound
	}
	out, err := s.store.RemoveLine(ctx, a.FacilityID, billID, lineID, func(l domain.Line) bool { return sourceModule != "" && l.SourceModule == sourceModule })
	if err != nil {
		return domain.Bill{}, err
	}
	if err := s.rec(ctx, a, "bill.line.remove", out, map[string]any{"line_id": lineID, "source": sourceModule}); err != nil {
		return domain.Bill{}, err
	}
	return out, nil
}

// ChargeRefJoined adds one line to the open bill and returns the id of the line (the existing one when the source was charged before).
// It is for a module that books the charge inside its own transaction (the context carries it, see platform/db.WithTx): the line
// commits or rolls back with the module's own writes. So that no second connection is needed while that transaction is open it reads
// nothing from the pool and writes no audit row; the calling module's audit row names the line. A paid bill answers
// domain.ErrAlreadyPaid. The line must carry a source.
func (s *Service) ChargeRefJoined(ctx context.Context, a authctx.Principal, billID string, l RefLine) (string, error) {
	if l.SourceModule == "" || l.SourceID == "" {
		return "", &domain.ValidationError{Fields: map[string]string{"line": "source needs both module and id"}}
	}
	if l.Amount < 0 || l.Amount > domain.MaxAmount || len([]rune(l.Label)) < domain.MinLabel || len([]rune(l.Label)) > domain.MaxLabel {
		return "", &domain.ValidationError{Fields: map[string]string{"line": "invalid label or amount"}}
	}
	b, err := s.store.AddLine(ctx, a.FacilityID, billID, domain.Line{Kind: l.Kind, Label: l.Label, Amount: l.Amount, Covered: l.Covered, Ref: l.Ref, Date: l.Date,
		SourceModule: l.SourceModule, SourceID: l.SourceID})
	if err != nil {
		return "", err
	}
	for _, ln := range b.Lines {
		if ln.SourceModule == l.SourceModule && ln.SourceID == l.SourceID {
			return ln.ID, nil
		}
	}
	return "", fmt.Errorf("charge line %s/%s not found after insert", l.SourceModule, l.SourceID)
}
