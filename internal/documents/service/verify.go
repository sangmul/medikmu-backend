package service

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
)

// NormalizeCode turns what a person typed into the stored form: upper case, no spaces or dashes, O to 0 and I or L to 1 (Crockford),
// grouped 4-4. ok is false when it is not 8 characters of the alphabet.
func NormalizeCode(in string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(in) {
		switch r {
		case '-', ' ':
			continue
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", r) {
			return "", false
		}
		b.WriteRune(r)
	}
	c := b.String()
	if len(c) != domain.CodeLen {
		return "", false
	}
	return c[:4] + "-" + c[4:], true
}

// MaskName keeps the first letter of each word and hides the rest: "Rendra Wijaya" becomes "R***** W*****".
func MaskName(name string) string {
	words := strings.Fields(name)
	for i, w := range words {
		r, size := utf8.DecodeRuneInString(w)
		words[i] = string(r) + strings.Repeat("*", utf8.RuneCountInString(w[size:]))
	}
	return strings.Join(words, " ")
}

// PublicDocument is what a third party may learn about a letter.
type PublicDocument struct {
	Valid        bool
	Verification domain.Verification
	TypeLabel    string
	PatientMask  string
}

// Verify checks a printed code (and optionally the printed number). It returns ErrNotFound for every miss, identically, and
// ValidationError for a malformed code. No letter content, date of birth, MRN or id is ever returned.
func (s *Service) Verify(ctx context.Context, code, number string) (PublicDocument, error) {
	norm, ok := NormalizeCode(code)
	if !ok {
		return PublicDocument{}, &domain.ValidationError{Fields: map[string]string{"code": "must be 8 characters"}}
	}
	v, err := s.store.Verify(ctx, norm, strings.TrimSpace(number))
	if err != nil {
		return PublicDocument{}, err
	}
	return PublicDocument{Valid: v.Status == domain.StatusIssued, Verification: v, TypeLabel: labels[v.Type], PatientMask: MaskName(v.PatientName)}, nil
}
