// Package service implements the audit log use cases: admin read and export, and client event intake.
package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// wib is Asia/Jakarta (no daylight saving). The caller's from/to are calendar days there.
var wib = time.FixedZone("WIB", 7*3600)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service is the audit log use cases.
type Service struct {
	store domain.Store
	audit audit.Recorder
}

// New returns a Service. audit records the export itself.
func New(store domain.Store, rec audit.Recorder) *Service { return &Service{store: store, audit: rec} }

// Query is the caller's filter, as received (strings, not yet validated).
type Query struct {
	From, To     string // YYYY-MM-DD
	ActorID      string
	Role         string
	Action       string
	PatientID    string
	ResourceType string
	Q            string
	Limit        int    // list only; 0 = default
	Cursor       string // list only
}

// Page is one page of the feed.
type Page struct {
	Data       []domain.Entry
	NextCursor string // empty on the last page
}

func isAdmin(who authctx.Principal) bool { return who.HasFacility() && who.Role == "admin" }

// List returns a page of the active facility's feed. Admin only.
func (s *Service) List(ctx context.Context, who authctx.Principal, q Query) (Page, error) {
	if !isAdmin(who) {
		return Page{}, domain.ErrForbidden
	}
	f, err := buildFilter(who.FacilityID, q)
	if err != nil {
		return Page{}, err
	}
	limit := q.Limit
	switch {
	case limit == 0:
		limit = domain.DefaultLimit
	case limit < 0 || limit > domain.MaxLimit:
		return Page{}, invalid("limit", "1-100")
	}
	var after *domain.Cursor
	if q.Cursor != "" {
		if after, err = decodeCursor(q.Cursor); err != nil {
			return Page{}, invalid("cursor", "cursor tidak valid")
		}
	}
	rows, err := s.store.List(ctx, f, after, limit+1)
	if err != nil {
		return Page{}, err
	}
	page := Page{Data: rows}
	if len(rows) > limit {
		page.Data = rows[:limit]
		last := page.Data[limit-1]
		page.NextCursor = encodeCursor(domain.Cursor{At: last.At, ID: last.ID})
	}
	return page, nil
}

// Export is a prepared CSV export: the row count is known (and audited) before any data is sent.
type Export struct {
	Rows int
	run  func(fn func(domain.Entry) error) error
}

// Run streams the rows, newest first.
func (e *Export) Run(fn func(domain.Entry) error) error { return e.run(fn) }

// PrepareExport validates the filters, refuses more than 100,000 rows and records `audit.export`. Admin only.
// If the audit entry cannot be written no data is released.
func (s *Service) PrepareExport(ctx context.Context, who authctx.Principal, q Query) (*Export, error) {
	if !isAdmin(who) {
		return nil, domain.ErrForbidden
	}
	f, err := buildFilter(who.FacilityID, q)
	if err != nil {
		return nil, err
	}
	n, err := s.store.Count(ctx, f, domain.MaxExportRows)
	if err != nil {
		return nil, err
	}
	if n > domain.MaxExportRows {
		return nil, domain.ErrRangeTooLarge
	}
	meta := map[string]any{"rows": n}
	if q.From != "" {
		meta["from"] = q.From
	}
	if q.To != "" {
		meta["to"] = q.To
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: "audit.export", Resource: "audit_log", Metadata: meta}); err != nil {
		return nil, err
	}
	return &Export{Rows: n, run: func(fn func(domain.Entry) error) error {
		return s.store.Stream(ctx, f, domain.MaxExportRows, fn)
	}}, nil
}

func buildFilter(facilityID string, q Query) (domain.Filter, error) {
	fields := map[string]string{}
	f := domain.Filter{FacilityID: facilityID, ActorID: q.ActorID, Role: q.Role, Action: strings.TrimSpace(q.Action),
		PatientID: q.PatientID, ResourceType: strings.TrimSpace(q.ResourceType), Q: strings.TrimSpace(q.Q)}
	var from, to time.Time
	var err error
	if q.From != "" {
		if from, err = time.ParseInLocation("2006-01-02", q.From, wib); err != nil {
			fields["from"] = "format tanggal YYYY-MM-DD"
		} else {
			f.From = &from
		}
	}
	if q.To != "" {
		if to, err = time.ParseInLocation("2006-01-02", q.To, wib); err != nil {
			fields["to"] = "format tanggal YYYY-MM-DD"
		} else {
			end := to.AddDate(0, 0, 1)
			f.To = &end
		}
	}
	if f.From != nil && f.To != nil {
		switch {
		case from.After(to):
			fields["from"] = "tanggal awal setelah tanggal akhir"
		case to.Sub(from) > time.Duration(domain.MaxRangeDays)*24*time.Hour:
			fields["from"] = "rentang maksimal 366 hari"
		}
	}
	if q.ActorID != "" && !uuidRe.MatchString(q.ActorID) {
		fields["actor_id"] = "bukan uuid"
	}
	if q.PatientID != "" && !uuidRe.MatchString(q.PatientID) {
		fields["patient_id"] = "bukan uuid"
	}
	if q.Role != "" && !domain.Roles[q.Role] {
		fields["role"] = "peran tidak dikenal"
	}
	if len(f.Q) > domain.MaxQueryLength {
		fields["q"] = "maksimal 80 karakter"
	}
	if len(f.Action) > 80 {
		fields["action"] = "maksimal 80 karakter"
	}
	if len(f.ResourceType) > 40 {
		fields["resource_type"] = "maksimal 40 karakter"
	}
	if len(fields) > 0 {
		return domain.Filter{}, &domain.ValidationError{Fields: fields}
	}
	return f, nil
}

func invalid(field, msg string) error {
	return &domain.ValidationError{Fields: map[string]string{field: msg}}
}

type cursorJSON struct {
	At string `json:"at"`
	ID string `json:"id"`
}

func encodeCursor(c domain.Cursor) string {
	b, _ := json.Marshal(cursorJSON{At: c.At.UTC().Format(time.RFC3339Nano), ID: c.ID})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (*domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var c cursorJSON
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	at, err := time.Parse(time.RFC3339Nano, c.At)
	if err != nil || !uuidRe.MatchString(c.ID) {
		return nil, errors.New("bad cursor")
	}
	return &domain.Cursor{At: at, ID: c.ID}, nil
}

// --- client event intake ---

// eventKeys lists, per allowed action, the metadata keys a client may send. Nothing else is accepted, so names and
// free text cannot slip into the log.
var eventKeys = map[string][]string{
	"report.export":      {"from", "to", "rows", "format"},
	"audit.export":       {"from", "to", "rows", "format"},
	"document.print":     {"kind", "copies"},
	"receipt.print":      {"copies"},
	"record.print":       {"copies"},
	"bill.receipt.print": {"copies"},
}

// EventActions returns the allowed client actions (for tests and docs).
func EventActions() map[string][]string { return eventKeys }

var (
	resourceTypeRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	tokenRe        = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{0,64}$`)
)

// EventInput is a client event as received.
type EventInput struct {
	Action       string
	ResourceType string
	ResourceID   string
	PatientID    string
	Metadata     map[string]any
}

// RecordEvent appends a client-originated event. Any staff role. Actor, role, facility, IP and time never come from
// the input.
func (s *Service) RecordEvent(ctx context.Context, who authctx.Principal, in EventInput) (string, error) {
	if !who.HasFacility() || !domain.Roles[who.Role] {
		return "", domain.ErrForbidden
	}
	keys, ok := eventKeys[in.Action]
	if !ok {
		return "", domain.ErrInvalidAction
	}
	fields := map[string]string{}
	if !resourceTypeRe.MatchString(in.ResourceType) {
		fields["resource_type"] = "huruf kecil, angka, garis bawah; maksimal 40"
	}
	if !tokenRe.MatchString(in.ResourceID) {
		fields["resource_id"] = "maksimal 64 karakter tanpa spasi"
	}
	if in.PatientID != "" && !uuidRe.MatchString(in.PatientID) {
		fields["patient_id"] = "bukan uuid"
	}
	if msg := checkMetadata(in.Metadata, keys); msg != "" {
		fields["metadata"] = msg
	}
	if len(fields) > 0 {
		return "", &domain.ValidationError{Fields: fields}
	}
	return s.store.Insert(ctx, domain.NewEvent{
		FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, IP: authctx.ClientIP(ctx),
		Action: in.Action, ResourceType: in.ResourceType, ResourceID: in.ResourceID, PatientID: in.PatientID, Metadata: in.Metadata,
	})
}

func checkMetadata(m map[string]any, allowed []string) string {
	if len(m) == 0 {
		return ""
	}
	if b, err := json.Marshal(m); err != nil || len(b) > 1024 {
		return "maksimal 1 KB"
	}
	for k, v := range m {
		found := false
		for _, a := range allowed {
			found = found || a == k
		}
		if !found {
			return fmt.Sprintf("kunci %q tidak diizinkan untuk aksi ini", k)
		}
		switch x := v.(type) {
		case bool:
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return fmt.Sprintf("nilai %q tidak valid", k)
			}
		case string:
			if !tokenRe.MatchString(x) {
				return fmt.Sprintf("nilai %q tidak valid", k)
			}
		default:
			return fmt.Sprintf("nilai %q harus berupa angka, boolean, atau teks pendek", k)
		}
	}
	return ""
}
