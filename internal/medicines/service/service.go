// Package service implements the catalog use cases. The catalog is reference data: it needs a signed-in user and nothing else.
package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/medicines/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// ErrForbidden is returned without a signed-in user.
var ErrForbidden = fmt.Errorf("forbidden")

var codeRe = regexp.MustCompile(`^[A-Z0-9_]{1,40}$`)

// Service holds the use cases.
type Service struct{ store domain.Store }

// New builds a Service.
func New(store domain.Store) *Service { return &Service{store: store} }

// Input is GET /medicines.
type Input struct {
	Q      string
	Form   string
	Limit  int
	Cursor string
}

// Page is a page of medicines; Next is "" on the last page.
type Page struct {
	Medicines []domain.Medicine
	Next      string
}

// List searches the catalog.
func (s *Service) List(ctx context.Context, who authctx.Principal, in Input) (Page, error) {
	if who.UserID == "" {
		return Page{}, ErrForbidden
	}
	f := map[string]string{}
	q := strings.TrimSpace(in.Q)
	if q != "" && utf8.RuneCountInString(q) < domain.MinQueryRune {
		f["q"] = fmt.Sprintf("minimal %d karakter", domain.MinQueryRune)
	}
	if utf8.RuneCountInString(q) > domain.MaxQueryRune {
		f["q"] = fmt.Sprintf("maksimal %d karakter", domain.MaxQueryRune)
	}
	form := strings.ToLower(strings.TrimSpace(in.Form))
	if form != "" && !domain.Forms[form] {
		f["form"] = "harus salah satu dari syrup, tablet, capsule, drops, cream, injection"
	}
	if in.Limit < 0 || in.Limit > domain.MaxLimit {
		f["limit"] = fmt.Sprintf("antara 1 dan %d", domain.MaxLimit)
	}
	cursor := ""
	if in.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		if err != nil || !strings.Contains(string(raw), "\x00") {
			f["cursor"] = "tidak valid"
		}
		cursor = string(raw)
	}
	if len(f) > 0 {
		return Page{}, &domain.ValidationError{Fields: f}
	}
	limit := in.Limit
	if limit == 0 {
		limit = domain.DefaultLimit
	}
	rows, err := s.store.List(ctx, domain.Query{Q: q, Form: form, Limit: limit, Cursor: cursor})
	if err != nil {
		return Page{}, err
	}
	page := Page{Medicines: rows}
	if len(rows) > limit {
		page.Medicines = rows[:limit]
		last := rows[limit-1]
		page.Next = base64.RawURLEncoding.EncodeToString([]byte(last.Name + "\x00" + last.ID))
	}
	return page, nil
}

// Get returns one medicine.
func (s *Service) Get(ctx context.Context, who authctx.Principal, id string) (domain.Medicine, error) {
	if who.UserID == "" {
		return domain.Medicine{}, ErrForbidden
	}
	if !codeRe.MatchString(id) {
		return domain.Medicine{}, domain.ErrNotFound
	}
	return s.store.Get(ctx, id)
}
