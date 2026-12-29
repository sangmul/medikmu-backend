package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Unclaimed is a BPJS-covered item that is in no claim. Problem is empty when it can be claimed.
type Unclaimed struct {
	domain.ClaimItem
	Problem string
}

const problemNoICD = "The diagnosis has no ICD-10 code."

func sortDx(dx []domain.Dx) []domain.Dx {
	out := append([]domain.Dx{}, dx...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Primary && !out[j].Primary })
	return out
}

// problem says why an item cannot be claimed yet, "" when it can.
func problem(covered int64, dx []domain.Dx) string {
	if covered <= 0 {
		return "Nothing on this bill is covered by BPJS."
	}
	for _, d := range dx {
		if strings.TrimSpace(d.Code) != "" {
			return ""
		}
	}
	return problemNoICD
}

func (s *Service) item(ctx context.Context, facilityID string, b domain.PaidBill) (Unclaimed, error) {
	_, covered, _ := b.Totals()
	dx, err := s.bills.Diagnoses(ctx, facilityID, b)
	if err != nil {
		return Unclaimed{}, fmt.Errorf("claim diagnoses: %w", err)
	}
	dx = sortDx(dx)
	return Unclaimed{
		ClaimItem: domain.ClaimItem{Kind: domain.KindBill, ID: b.ID, Label: strings.TrimSpace(b.Number + " " + b.PatientName), Amount: covered, Date: b.Date, Dx: dx},
		Problem:   problem(covered, dx),
	}, nil
}

// Unclaimed lists the covered value of paid bills that is in no claim, oldest first.
func (s *Service) Unclaimed(ctx context.Context, a authctx.Principal) ([]Unclaimed, error) {
	if !canRead(a) {
		return nil, domain.ErrForbidden
	}
	bills, err := s.bills.PaidBetween(ctx, a.FacilityID, beginning, s.now().AddDate(0, 0, 2))
	if err != nil {
		return nil, fmt.Errorf("claim bills: %w", err)
	}
	claimed, err := s.store.ClaimedItems(ctx, a.FacilityID)
	if err != nil {
		return nil, err
	}
	out := []Unclaimed{}
	for _, b := range bills {
		if _, covered, _ := b.Totals(); covered == 0 || claimed[domain.KindBill+":"+b.ID] {
			continue
		}
		it, err := s.item(ctx, a.FacilityID, b)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, nil
}

// ItemRef names an item to claim.
type ItemRef struct{ Kind, ID string }

// MaxClaimItems bounds one claim.
const MaxClaimItems = 200

// CreateClaim batches items into a draft claim.
func (s *Service) CreateClaim(ctx context.Context, a authctx.Principal, refs []ItemRef) (domain.Claim, error) {
	if !canWrite(a) {
		return domain.Claim{}, domain.ErrForbidden
	}
	if len(refs) == 0 || len(refs) > MaxClaimItems {
		return domain.Claim{}, bad("items", "give 1 to 200 items")
	}
	seen := map[string]bool{}
	var ids []string
	for _, r := range refs {
		switch r.Kind {
		case domain.KindBill:
		case domain.KindPharmacy:
			return domain.Claim{}, bad("items", "pharmacy sales cannot be claimed yet")
		default:
			return domain.Claim{}, bad("items", "kind must be bill or pharmacy_sale")
		}
		k := r.Kind + ":" + r.ID
		if r.ID == "" || seen[k] {
			return domain.Claim{}, bad("items", "each item once, with an id")
		}
		seen[k] = true
		ids = append(ids, r.ID)
	}
	claimed, err := s.store.ClaimedItems(ctx, a.FacilityID)
	if err != nil {
		return domain.Claim{}, err
	}
	for k := range seen {
		if claimed[k] {
			return domain.Claim{}, domain.ErrItemAlreadyClaimed
		}
	}
	bills, err := s.bills.PaidByIDs(ctx, a.FacilityID, ids)
	if err != nil {
		return domain.Claim{}, fmt.Errorf("claim bills: %w", err)
	}
	byID := map[string]domain.PaidBill{}
	for _, b := range bills {
		byID[b.ID] = b
	}
	var c domain.Claim
	blocked := map[string]string{}
	for _, r := range refs {
		b, ok := byID[r.ID]
		if !ok {
			return domain.Claim{}, bad("items", "a bill was not found or is not paid")
		}
		it, err := s.item(ctx, a.FacilityID, b)
		if err != nil {
			return domain.Claim{}, err
		}
		if it.Problem != "" {
			blocked[r.ID] = it.Problem
			continue
		}
		c.Items = append(c.Items, it.ClaimItem)
		c.Total += it.Amount
		if c.From == "" || it.Date < c.From {
			c.From = it.Date
		}
		if it.Date > c.To {
			c.To = it.Date
		}
	}
	if len(blocked) > 0 {
		return domain.Claim{}, &domain.ValidationError{Code: "claim_blocked", Fields: blocked}
	}
	c.Status = domain.ClaimDraft
	out, err := s.store.CreateClaim(ctx, a.FacilityID, a.UserID, c, s.now().UTC())
	if err != nil {
		return domain.Claim{}, err
	}
	if err := s.record(ctx, a, "accounting.claim.create", "bpjs_claim", out.ID, map[string]any{"items": len(out.Items), "total": out.Total}); err != nil {
		return domain.Claim{}, err
	}
	return out, nil
}

// ClaimsPage is a page of claims.
type ClaimsPage struct {
	Data       []domain.Claim
	NextCursor string
}

// ListClaims lists claims, newest first.
func (s *Service) ListClaims(ctx context.Context, a authctx.Principal, status, cursor string, limit int) (ClaimsPage, error) {
	if !canRead(a) {
		return ClaimsPage{}, domain.ErrForbidden
	}
	switch status {
	case "", domain.ClaimDraft, domain.ClaimSubmitted, domain.ClaimPaid:
	default:
		return ClaimsPage{}, bad("status", "must be draft, submitted or paid")
	}
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return ClaimsPage{}, bad("limit", "must be 1 to 100")
	}
	rows, err := s.store.ListClaims(ctx, a.FacilityID, status, cursor, limit+1)
	if err != nil {
		return ClaimsPage{}, err
	}
	p := ClaimsPage{Data: rows}
	if len(rows) > limit {
		p.Data = rows[:limit]
		last := rows[limit-1]
		p.NextCursor = ClaimCursor(last)
	}
	if p.Data == nil {
		p.Data = []domain.Claim{}
	}
	return p, nil
}

// GetClaim returns one claim.
func (s *Service) GetClaim(ctx context.Context, a authctx.Principal, id string) (domain.Claim, error) {
	if !canRead(a) {
		return domain.Claim{}, domain.ErrForbidden
	}
	return s.store.Claim(ctx, a.FacilityID, id)
}

// SubmitClaim marks a draft submitted. Bookkeeping only.
func (s *Service) SubmitClaim(ctx context.Context, a authctx.Principal, id string) (domain.Claim, error) {
	if !canWrite(a) {
		return domain.Claim{}, domain.ErrForbidden
	}
	out, err := s.store.Submit(ctx, a.FacilityID, id, s.now().UTC())
	if err != nil {
		return domain.Claim{}, err
	}
	if err := s.record(ctx, a, "accounting.claim.submit", "bpjs_claim", out.ID, map[string]any{"total": out.Total}); err != nil {
		return domain.Claim{}, err
	}
	return out, nil
}

// PaidInput is the remittance of a claim.
type PaidInput struct{ PaidOn, Reference string }

// MarkClaimPaid marks a submitted claim paid and posts Dr 1120, Cr 1200 at the payment date.
func (s *Service) MarkClaimPaid(ctx context.Context, a authctx.Principal, id string, in PaidInput) (domain.Claim, error) {
	if !canWrite(a) {
		return domain.Claim{}, domain.ErrForbidden
	}
	ref := strings.TrimSpace(in.Reference)
	if len([]rune(ref)) > domain.MaxRef {
		return domain.Claim{}, bad("reference", "must be at most 60 characters")
	}
	loc := s.location(ctx, a.FacilityID)
	now := s.now().UTC()
	paidAt := now
	if in.PaidOn != "" {
		day, ok := parseDate(in.PaidOn, loc)
		if !ok {
			return domain.Claim{}, bad("paid_on", "must be a date, YYYY-MM-DD")
		}
		if day.After(now) {
			return domain.Claim{}, bad("paid_on", "cannot be in the future")
		}
		if in.PaidOn != now.In(loc).Format(domain.DateLayout) {
			paidAt = day.Add(12 * time.Hour).UTC()
		}
	}
	if _, err := s.store.Claim(ctx, a.FacilityID, id); err != nil {
		return domain.Claim{}, err
	}
	if err := s.locked(ctx, a.FacilityID, paidAt); err != nil {
		return domain.Claim{}, err
	}
	out, err := s.store.MarkPaid(ctx, a.FacilityID, id, ref, paidAt, func(c domain.Claim) error {
		if c.Status != domain.ClaimSubmitted {
			return domain.ErrInvalidTransition
		}
		return nil
	})
	if err != nil {
		return domain.Claim{}, err
	}
	if err := s.record(ctx, a, "accounting.claim.paid", "bpjs_claim", out.ID, map[string]any{"total": out.Total}); err != nil {
		return domain.Claim{}, err
	}
	return out, nil
}

// ClaimCursor is the cursor of a claim row in a newest-first list.
func ClaimCursor(c domain.Claim) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", c.CreatedAt.UnixNano(), c.ID)))
}
