package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auditlog/auditlogtest"
	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
	"github.com/sangmul/medikmu-backend/internal/auditlog/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const fac = "b0000000-0000-4000-8000-000000000001"

func principal(role string) authctx.Principal {
	return authctx.Principal{UserID: "a0000000-0000-4000-8000-000000000001", FacilityID: fac, Role: role}
}

func newSvc() (*service.Service, *auditlogtest.Fake, *audit.Memory) {
	st, rec := &auditlogtest.Fake{}, &audit.Memory{}
	return service.New(st, rec), st, rec
}

func TestReadAndExportAreAdminOnly(t *testing.T) {
	svc, _, rec := newSvc()
	ctx := context.Background()
	for _, who := range []authctx.Principal{
		principal("doctor"), principal("nurse"), principal("pharmacist"), principal("finance"), principal("staff"),
		{UserID: "u"}, // no active facility
	} {
		if _, err := svc.List(ctx, who, service.Query{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("list as %q: want ErrForbidden, got %v", who.Role, err)
		}
		if _, err := svc.PrepareExport(ctx, who, service.Query{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("export as %q: want ErrForbidden, got %v", who.Role, err)
		}
	}
	if len(rec.Actions()) != 0 {
		t.Fatalf("a refused export must not be audited: %v", rec.Actions())
	}
	if _, err := svc.List(ctx, principal("admin"), service.Query{}); err != nil {
		t.Fatal(err)
	}
}

func TestList_FilterValidationAndFacilityScope(t *testing.T) {
	svc, st, _ := newSvc()
	ctx := context.Background()
	tests := []struct {
		name  string
		q     service.Query
		field string
	}{
		{"from after to", service.Query{From: "2026-11-30", To: "2026-11-01"}, "from"},
		{"range over 366 days", service.Query{From: "2025-01-01", To: "2026-11-29"}, "from"},
		{"bad date", service.Query{From: "29-11-2026"}, "from"},
		{"bad actor", service.Query{ActorID: "nope"}, "actor_id"},
		{"bad patient", service.Query{PatientID: "nope"}, "patient_id"},
		{"bad role", service.Query{Role: "owner"}, "role"},
		{"long q", service.Query{Q: strings.Repeat("a", 81)}, "q"},
		{"limit too big", service.Query{Limit: 101}, "limit"},
		{"bad cursor", service.Query{Cursor: "!!"}, "cursor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.List(ctx, principal("admin"), tt.q)
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || ve.Fields[tt.field] == "" {
				t.Fatalf("want validation error on %q, got %v", tt.field, err)
			}
		})
	}

	if _, err := svc.List(ctx, principal("admin"), service.Query{From: "2026-11-01", To: "2026-11-29", Role: "staff"}); err != nil {
		t.Fatal(err)
	}
	if st.LastList.FacilityID != fac {
		t.Fatalf("the facility must come from the token, got %q", st.LastList.FacilityID)
	}
	// Calendar days are Asia/Jakarta; To is inclusive, so the filter ends at the start of the next day.
	if got := st.LastList.From.UTC().Format(time.RFC3339); got != "2026-10-31T17:00:00Z" {
		t.Fatalf("from: %s", got)
	}
	if got := st.LastList.To.UTC().Format(time.RFC3339); got != "2026-11-29T17:00:00Z" {
		t.Fatalf("to: %s", got)
	}
}

func TestList_Paging(t *testing.T) {
	svc, st, _ := newSvc()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		st.Entries = append(st.Entries, domain.Entry{ID: "e0000000-0000-4000-8000-00000000000" + string(rune('1'+i)), At: time.Unix(1_700_000_000-int64(i), 0).UTC()})
	}
	page, err := svc.List(ctx, principal("admin"), service.Query{Limit: 2})
	if err != nil || len(page.Data) != 2 || page.NextCursor == "" {
		t.Fatalf("first page: %v %+v", err, page)
	}
	if st.LastLimit != 3 {
		t.Fatalf("store should be asked for limit+1, got %d", st.LastLimit)
	}
	if _, err := svc.List(ctx, principal("admin"), service.Query{Limit: 2, Cursor: page.NextCursor}); err != nil {
		t.Fatal(err)
	}
	if st.LastAfter == nil || st.LastAfter.ID != page.Data[1].ID || !st.LastAfter.At.Equal(page.Data[1].At) {
		t.Fatalf("cursor must point at the last returned entry: %+v", st.LastAfter)
	}
	st.Entries = st.Entries[:1]
	if page, _ := svc.List(ctx, principal("admin"), service.Query{Limit: 2}); page.NextCursor != "" {
		t.Fatal("last page has no cursor")
	}
}

func TestExport_AuditedBeforeDataAndSizeCapped(t *testing.T) {
	svc, st, rec := newSvc()
	ctx := context.Background()
	st.Entries = []domain.Entry{{ID: "1"}, {ID: "2"}}
	job, err := svc.PrepareExport(ctx, principal("admin"), service.Query{From: "2026-11-01", To: "2026-11-29"})
	if err != nil || job.Rows != 2 {
		t.Fatalf("prepare: %v %+v", err, job)
	}
	if len(rec.Entries) != 1 {
		t.Fatalf("export must be audited before any data is released: %+v", rec.Entries)
	}
	e := rec.Entries[0]
	if e.Action != "audit.export" || e.FacilityID != fac || e.Metadata["rows"] != 2 || e.Metadata["from"] != "2026-11-01" || e.Metadata["to"] != "2026-11-29" {
		t.Fatalf("audit entry: %+v", e)
	}

	rec.Err = errors.New("db down")
	if _, err := svc.PrepareExport(ctx, principal("admin"), service.Query{}); err == nil {
		t.Fatal("when the audit entry cannot be written no data may be released")
	}
	rec.Err = nil

	st.Entries = make([]domain.Entry, domain.MaxExportRows+1)
	if _, err := svc.PrepareExport(ctx, principal("admin"), service.Query{}); !errors.Is(err, domain.ErrRangeTooLarge) {
		t.Fatalf("want ErrRangeTooLarge, got %v", err)
	}
}

func TestRecordEvent(t *testing.T) {
	svc, st, _ := newSvc()
	ctx := authctx.WithClientIP(context.Background(), "203.0.113.7")
	who := principal("nurse")

	id, err := svc.RecordEvent(ctx, who, service.EventInput{Action: "report.export", ResourceType: "report", ResourceID: "immunization_register",
		Metadata: map[string]any{"from": "2026-11-01", "to": "2026-11-29", "rows": float64(12)}})
	if err != nil || id == "" {
		t.Fatalf("record: %q %v", id, err)
	}
	e := st.Events[0]
	if e.FacilityID != fac || e.ActorID != who.UserID || e.ActorRole != "nurse" || e.IP != "203.0.113.7" {
		t.Fatalf("actor, role, facility and IP come from the token and request: %+v", e)
	}

	if _, err := svc.RecordEvent(ctx, authctx.Principal{UserID: "u"}, service.EventInput{Action: "report.export", ResourceType: "report"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("no facility: %v", err)
	}
	if _, err := svc.RecordEvent(ctx, who, service.EventInput{Action: "patient.delete", ResourceType: "patient"}); !errors.Is(err, domain.ErrInvalidAction) {
		t.Fatalf("unknown action: %v", err)
	}
	if len(st.Events) != 1 {
		t.Fatal("rejected events must not be stored")
	}
}

func TestRecordEvent_Validation(t *testing.T) {
	svc, _, _ := newSvc()
	ctx := context.Background()
	big := strings.Repeat("a", 64)
	tests := []struct {
		name  string
		in    service.EventInput
		field string
	}{
		{"bad resource type", service.EventInput{Action: "report.export", ResourceType: "Report!"}, "resource_type"},
		{"resource id with spaces", service.EventInput{Action: "report.export", ResourceType: "report", ResourceID: "a b"}, "resource_id"},
		{"bad patient", service.EventInput{Action: "report.export", ResourceType: "report", PatientID: "x"}, "patient_id"},
		{"unknown metadata key", service.EventInput{Action: "report.export", ResourceType: "report", Metadata: map[string]any{"patient_name": "Budi"}}, "metadata"},
		{"key of another action", service.EventInput{Action: "receipt.print", ResourceType: "bill", Metadata: map[string]any{"rows": float64(1)}}, "metadata"},
		{"free text with spaces", service.EventInput{Action: "document.print", ResourceType: "document", Metadata: map[string]any{"kind": "Budi Hartono"}}, "metadata"},
		{"nested value", service.EventInput{Action: "report.export", ResourceType: "report", Metadata: map[string]any{"from": map[string]any{"a": 1}}}, "metadata"},
		{"null value", service.EventInput{Action: "report.export", ResourceType: "report", Metadata: map[string]any{"from": nil}}, "metadata"},
		{"over 1 KB", service.EventInput{Action: "report.export", ResourceType: "report", Metadata: map[string]any{
			"from": big, "to": big, "format": big, "rows": float64(1), "x": strings.Repeat("a", 1100)}}, "metadata"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.RecordEvent(ctx, principal("staff"), tt.in)
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || ve.Fields[tt.field] == "" {
				t.Fatalf("want validation error on %q, got %v", tt.field, err)
			}
		})
	}
}

// Every allowed client action has a closed list of metadata keys, none of which can carry a name, e-mail or NIK.
func TestEventSchemasHoldNoPII(t *testing.T) {
	banned := []string{"name", "email", "nik", "phone", "address", "diagnosis", "note", "text", "patient"}
	for action, keys := range service.EventActions() {
		for _, k := range keys {
			for _, b := range banned {
				if strings.Contains(k, b) {
					t.Errorf("%s allows metadata key %q", action, k)
				}
			}
		}
	}
	if _, ok := service.EventActions()["audit.export"]; !ok {
		t.Fatal("audit.export must be an allowed client action")
	}
}
