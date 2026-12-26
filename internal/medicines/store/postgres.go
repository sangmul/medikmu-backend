// Package store reads the medicine catalog.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/medicines/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// Only a reviewed medicine_info row is joined: pending text never reaches the patient app.
const cols = `m.code, m.name, COALESCE(m.strength, ''), m.medicine_group, m.form, m.active_ingredient,
	i.code, i.brand_examples, i.indications, i.how_to_take, i.warnings, i.side_effects, i.interactions, i.storage,
	i.pregnancy_category, i.prescription_only, i.source`

const from = ` FROM medicines m LEFT JOIN medicine_info i ON i.code = m.code AND i.review_status = 'reviewed'`

func scan(r pgx.Row) (domain.Medicine, error) {
	var m domain.Medicine
	var (
		infoCode                                       *string
		brands, warnings, effects                      []string
		indications, howTo, storage, pregnancy, source *string
		interactions                                   []byte
		rxOnly                                         *bool
	)
	if err := r.Scan(&m.ID, &m.Name, &m.Strength, &m.Class, &m.Form, &m.ActiveIngredient,
		&infoCode, &brands, &indications, &howTo, &warnings, &effects, &interactions, &storage, &pregnancy, &rxOnly, &source); err != nil {
		return m, err
	}
	if infoCode == nil {
		return m, nil
	}
	info := &domain.Info{BrandExamples: brands, Warnings: warnings, SideEffects: effects, PrescriptionOnly: rxOnly,
		Indications: deref(indications), HowToTake: deref(howTo), Storage: deref(storage), PregnancyCategory: deref(pregnancy), Source: deref(source)}
	if err := json.Unmarshal(interactions, &info.Interactions); err != nil {
		return m, fmt.Errorf("decode interactions of %s: %w", m.ID, err)
	}
	m.Info = info
	return m, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// List returns up to Limit+1 medicines (the caller trims) ordered by lower(name), code.
func (s *Postgres) List(ctx context.Context, q domain.Query) ([]domain.Medicine, error) {
	args := []any{}
	var where []string
	if q.Q != "" {
		r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		args = append(args, "%"+r.Replace(q.Q)+"%")
		n := "$" + strconv.Itoa(len(args))
		where = append(where, `(m.name ILIKE `+n+` ESCAPE '\' OR m.active_ingredient ILIKE `+n+` ESCAPE '\')`)
	}
	if q.Form != "" {
		args = append(args, q.Form)
		where = append(where, "m.form = $"+strconv.Itoa(len(args)))
	}
	if q.Cursor != "" {
		name, code, _ := strings.Cut(q.Cursor, "\x00")
		args = append(args, strings.ToLower(name), code)
		where = append(where, fmt.Sprintf("(lower(m.name), m.code) > ($%d, $%d)", len(args)-1, len(args)))
	}
	sql := `SELECT ` + cols + from
	if len(where) > 0 {
		sql += ` WHERE ` + strings.Join(where, " AND ")
	}
	sql += ` ORDER BY lower(m.name), m.code LIMIT ` + strconv.Itoa(q.Limit+1)
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("list medicines: %w", err)
	}
	defer rows.Close()
	out := []domain.Medicine{}
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan medicine: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get returns one medicine by code.
func (s *Postgres) Get(ctx context.Context, id string) (domain.Medicine, error) {
	m, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE m.code = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Medicine{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Medicine{}, fmt.Errorf("get medicine: %w", err)
	}
	return m, nil
}
