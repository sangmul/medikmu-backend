// Package audit records who accessed or changed sensitive data. Every module that touches patient
// data takes a Recorder and calls it before returning data (fail closed: if recording fails, the
// request fails). Never put PII or medical content in an Entry; IDs only.
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

// Entry is one audit record.
type Entry struct {
	FacilityID string
	ActorID    string
	Action     string // e.g. "patient.read"
	Resource   string // e.g. "patient"
	ResourceID string // optional

	// Optional. ActorRole defaults to the caller's role in the request context. PatientID defaults to ResourceID when
	// Resource is "patient". The client IP comes from the request context. Metadata holds IDs, enums and amounts only.
	ActorRole string
	PatientID string
	Metadata  map[string]any
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Fill returns e with the optional fields defaulted from the context, as Postgres.Record stores it.
func (e Entry) Fill(ctx context.Context) Entry {
	if e.ActorRole == "" {
		if p, ok := authctx.From(ctx); ok && p.UserID == e.ActorID && p.FacilityID == e.FacilityID {
			e.ActorRole = p.Role
		}
	}
	if e.PatientID == "" && e.Resource == "patient" && uuidRe.MatchString(e.ResourceID) {
		e.PatientID = e.ResourceID
	}
	if !uuidRe.MatchString(e.PatientID) {
		e.PatientID = ""
	}
	return e
}

// Recorder persists audit entries.
type Recorder interface {
	Record(ctx context.Context, e Entry) error
}

// Postgres writes entries to the audit_logs table (append-only: a database trigger rejects UPDATE and DELETE).
type Postgres struct{ pool *pgxpool.Pool }

// NewPostgres returns a Recorder backed by the given pool.
func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// Record inserts the entry.
func (p *Postgres) Record(ctx context.Context, e Entry) error {
	e = e.Fill(ctx)
	var facility, actor, resourceID, role, patient *string
	if e.FacilityID != "" {
		facility = &e.FacilityID
	}
	if e.ActorID != "" {
		actor = &e.ActorID
	}
	if e.ResourceID != "" {
		resourceID = &e.ResourceID
	}
	if e.ActorRole != "" {
		role = &e.ActorRole
	}
	if e.PatientID != "" {
		patient = &e.PatientID
	}
	meta := []byte("{}")
	if len(e.Metadata) > 0 {
		var err error
		if meta, err = json.Marshal(e.Metadata); err != nil {
			return fmt.Errorf("encode audit metadata: %w", err)
		}
	}
	var ip *string
	if v := authctx.ClientIP(ctx); v != "" {
		ip = &v
	}
	var exec interface {
		Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	} = p.pool
	if tx, ok := db.TxFrom(ctx); ok {
		exec = tx // a module that owns a transaction carries it in ctx: the audit row commits or rolls back with the change
	}
	_, err := exec.Exec(ctx,
		`INSERT INTO audit_logs (facility_id, actor_id, action, resource, resource_id, actor_role, patient_id, metadata, ip)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		facility, actor, e.Action, e.Resource, resourceID, role, patient, meta, ip)
	if err != nil {
		return fmt.Errorf("record audit entry: %w", err)
	}
	return nil
}

// Memory is an in-memory Recorder for tests.
type Memory struct {
	mu      sync.Mutex
	Entries []Entry
	// Err, when set, makes Record fail (to test fail-closed behavior).
	Err error
}

// Record appends the entry unless Err is set.
func (m *Memory) Record(_ context.Context, e Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.Entries = append(m.Entries, e)
	return nil
}

// Actions returns the recorded actions in order.
func (m *Memory) Actions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.Entries))
	for i, e := range m.Entries {
		out[i] = e.Action
	}
	return out
}
