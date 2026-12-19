// Package domain holds the patient-facing medicine catalog (#38): reference data any signed-in user may read, with no patient data.
// It reads the same `medicines` table the prescribing formulary uses. Only what that table holds is returned: fields that need a
// licensed or clinically reviewed source (brand names, indications, warnings, side effects, interactions, pregnancy category) are
// empty until one is chosen, so the app never shows unreviewed clinical text.
package domain

import (
	"context"
	"errors"
)

// ErrNotFound is an unknown medicine.
var ErrNotFound = errors.New("medicine not found")

// ValidationError lists invalid fields.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Limits.
const (
	DefaultLimit = 20
	MaxLimit     = 50
	MinQueryRune = 2
	MaxQueryRune = 80
	// Source names where the catalog comes from.
	Source = "Formularium Medikmu"
)

// Forms a client may filter by.
var Forms = map[string]bool{"syrup": true, "tablet": true, "capsule": true, "drops": true, "cream": true, "injection": true}

// Medicine is a catalog entry. ID is the formulary code.
type Medicine struct {
	ID               string
	Name             string
	Form             string
	Strength         string
	Class            string
	ActiveIngredient string
}

// Query selects a page, keyset ordered by name then code.
type Query struct {
	Q      string
	Form   string
	Limit  int
	Cursor string // the last item of the previous page: "name\x00code"
}

// Store reads the catalog.
type Store interface {
	List(ctx context.Context, q Query) ([]Medicine, error)
	Get(ctx context.Context, id string) (Medicine, error)
}
