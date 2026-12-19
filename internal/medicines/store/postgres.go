// Package store reads the medicine catalog.
package store

import (
	"context"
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

const cols = `code, name, COALESCE(strength, ''), medicine_group, form, active_ingredient`

func scan(r pgx.Row) (domain.Medicine, error) {
	var m domain.Medicine
	err := r.Scan(&m.ID, &m.Name, &m.Strength, &m.Class, &m.Form, &m.ActiveIngredient)
	return m, err
}

// List returns up to Limit+1 medicines (the caller trims) ordered by lower(name), code.
func (s *Postgres) List(ctx context.Context, q domain.Query) ([]domain.Medicine, error) {
	args := []any{}
	var where []string
	if q.Q != "" {
		r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		args = append(args, "%"+r.Replace(q.Q)+"%")
		n := "$" + strconv.Itoa(len(args))
		where = append(where, `(name ILIKE `+n+` ESCAPE '\' OR active_ingredient ILIKE `+n+` ESCAPE '\')`)
	}
	if q.Form != "" {
		args = append(args, q.Form)
		where = append(where, "form = $"+strconv.Itoa(len(args)))
	}
	if q.Cursor != "" {
		name, code, _ := strings.Cut(q.Cursor, "\x00")
		args = append(args, strings.ToLower(name), code)
		where = append(where, fmt.Sprintf("(lower(name), code) > ($%d, $%d)", len(args)-1, len(args)))
	}
	sql := `SELECT ` + cols + ` FROM medicines`
	if len(where) > 0 {
		sql += ` WHERE ` + strings.Join(where, " AND ")
	}
	sql += ` ORDER BY lower(name), code LIMIT ` + strconv.Itoa(q.Limit+1)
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
	m, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM medicines WHERE code = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Medicine{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Medicine{}, fmt.Errorf("get medicine: %w", err)
	}
	return m, nil
}
