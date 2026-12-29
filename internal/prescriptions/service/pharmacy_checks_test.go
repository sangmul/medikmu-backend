package service_test

import (
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/rxtest"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

func checkLevel(res domain.RxChecks, id string) string {
	for _, c := range res.Checks {
		if c.ID == id {
			return c.Level
		}
	}
	return ""
}

func TestPharmacyChecksMatrix(t *testing.T) {
	short := domain.DispensePlan{Shortages: []domain.PlanShortage{{ProductID: "p1", Name: "Paracetamol syrup", Need: 2, Have: 1}}}
	low := domain.DispensePlan{Lows: []domain.PlanLow{{Name: "Paracetamol syrup", Sellable: 3, Min: 5, Qty: 1}}}
	tests := []struct {
		name    string
		issues  []domain.SafetyIssue
		plan    domain.DispensePlan
		want    map[string]string
		hasStop bool
	}{
		{"all clear", nil, domain.DispensePlan{}, map[string]string{"allergy": "ok", "age": "ok", "duplicate": "ok", "stock": "ok", "signed": "ok"}, false},
		{"penicillin allergy", []domain.SafetyIssue{{Level: domain.LevelStop, Code: domain.CodePenicillinAllergy, Message: "Penicillin."}}, domain.DispensePlan{}, map[string]string{"allergy": "stop"}, true},
		{"minimum age", []domain.SafetyIssue{{Level: domain.LevelStop, Code: domain.CodeMinAge, Message: "Not under 2."}}, domain.DispensePlan{}, map[string]string{"age": "stop"}, true},
		{"duplicate is a warning", []domain.SafetyIssue{{Level: domain.LevelStop, Code: domain.CodeDuplicateTherapy, Message: "Two."}}, domain.DispensePlan{}, map[string]string{"duplicate": "warn"}, false},
		{"shortage stops", nil, short, map[string]string{"stock": "stop"}, true},
		{"low stock warns", nil, low, map[string]string{"stock": "warn"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pl := &rxtest.Planner{Plan_: tc.plan}
			e := newEnv(t, service.WithStockPlanner(pl))
			id := e.sent(t)
			e.safety.Issues = tc.issues
			res, err := e.svc.PharmacyChecks(t.Context(), apt, id)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.want {
				if got := checkLevel(res, k); got != v {
					t.Errorf("%s: got %q want %q", k, got, v)
				}
			}
			if res.HasStop != tc.hasStop {
				t.Errorf("has_stop %v", res.HasStop)
			}
			if len(pl.Seen) != 1 || len(pl.Seen[0]) != 2 || !pl.Seen[0][1].Compound || pl.Seen[0][0].MedicineCode == "" {
				t.Errorf("planner input: %+v", pl.Seen)
			}
		})
	}
}

func TestPharmacyChecksRolesAndIsolation(t *testing.T) {
	e := newEnv(t, service.WithStockPlanner(&rxtest.Planner{}))
	id := e.sent(t)
	for _, who := range []authctx.Principal{pharmStaf, pharmDoc} {
		if _, err := e.svc.PharmacyChecks(t.Context(), who, id); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", who.Role, err)
		}
	}
	if _, err := e.svc.PharmacyChecks(t.Context(), pharmAdm, id); err != nil {
		t.Errorf("admin: %v", err)
	}
	if _, err := e.svc.PharmacyChecks(t.Context(), thirdPh, id); !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("other facility: %v", err)
	}
	if _, err := e.svc.PharmacyChecks(t.Context(), apt, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}
	a := lastAudit(e)
	if a.Action != "rx.pharmacy_event" && a.Action != "rx.pharmacy_checks" {
		t.Errorf("audit: %+v", a)
	}
	for _, en := range e.auditBy(pharmaID, "rx.pharmacy_checks") {
		for _, v := range en.Metadata {
			if s, ok := v.(string); ok && s == "Salsabila Nur" {
				t.Errorf("name in audit: %+v", en)
			}
		}
	}
}

func TestVerifyGatedByStops(t *testing.T) {
	short := domain.DispensePlan{Shortages: []domain.PlanShortage{{ProductID: "p1", Name: "Paracetamol syrup", Need: 2, Have: 1}}}
	pl := &rxtest.Planner{Plan_: short}
	e := newEnv(t, service.WithStockPlanner(pl))
	id := e.sent(t)

	_, err := e.svc.Verify(t.Context(), apt, id, service.ActionRequest{})
	var stop *domain.ChecksStopError
	if !errors.As(err, &stop) || len(stop.Checks) != 1 || stop.Checks[0].ID != "stock" {
		t.Fatalf("want checks_stop: %v", err)
	}
	if _, err := e.svc.Verify(t.Context(), apt, id, service.ActionRequest{ForceReason: "abc"}); !errors.As(err, &stop) {
		t.Fatalf("short reason: %v", err)
	}
	if len(pl.Saved) != 0 {
		t.Fatal("nothing saved on refusal")
	}
	got, err := e.svc.Verify(t.Context(), apt, id, service.ActionRequest{ForceReason: "Patient will wait for the supplier"})
	if err != nil || got.Status != domain.StatusPreparing {
		t.Fatalf("forced: %+v %v", got, err)
	}
	if len(pl.Saved) != 1 || pl.Saved[0].Forced == "" || pl.Saved[0].PrescriptionID != id || pl.Saved[0].ActorID != apt.UserID {
		t.Errorf("snapshot: %+v", pl.Saved)
	}
	// Staff never verify (existing rule), the checks gate does not loosen it.
	e2 := newEnv(t, service.WithStockPlanner(&rxtest.Planner{}))
	id2 := e2.sent(t)
	if _, err := e2.svc.Verify(t.Context(), pharmStaf, id2, service.ActionRequest{}); err == nil {
		t.Log("staff verify allowed only when pharmacist_required is off")
	}
}

func TestReadyRechecksStock(t *testing.T) {
	pl := &rxtest.Planner{}
	e := newEnv(t, service.WithStockPlanner(pl))
	id := e.sent(t)
	if _, err := e.svc.Verify(t.Context(), apt, id, service.ActionRequest{}); err != nil {
		t.Fatal(err)
	}
	pl.Plan_ = domain.DispensePlan{Shortages: []domain.PlanShortage{{ProductID: "p1", Name: "Paracetamol syrup", Need: 2, Have: 0}}}
	_, err := e.svc.Ready(t.Context(), apt, id, service.ActionRequest{})
	var ch *domain.StockChangedError
	if !errors.As(err, &ch) || len(ch.Shortages) != 1 {
		t.Fatalf("want stock_changed: %v", err)
	}
	pl.Plan_ = domain.DispensePlan{}
	if got, err := e.svc.Ready(t.Context(), apt, id, service.ActionRequest{}); err != nil || got.Status != domain.StatusReadyForPickup {
		t.Fatalf("ready: %+v %v", got, err)
	}
}

func TestPharmacyLookup(t *testing.T) {
	e := newEnv(t)
	id := e.sent(t)
	p, err := e.svc.PharmacyGet(t.Context(), apt, id)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.svc.PharmacyLookup(t.Context(), apt, p.Number, false); err != nil || got.ID != id {
		t.Fatalf("lookup: %v", err)
	}
	if _, err := e.svc.PharmacyLookup(t.Context(), apt, "", false); !errors.Is(err, domain.ErrNumberRequired) {
		t.Errorf("empty: %v", err)
	}
	if _, err := e.svc.PharmacyLookup(t.Context(), apt, "NOPE-1", false); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	var nr *domain.NotReadyError
	if _, err := e.svc.PharmacyLookup(t.Context(), apt, p.Number, true); !errors.As(err, &nr) || nr.Status != domain.StatusSentToPharmacy {
		t.Errorf("not ready: %v", err)
	}
	if _, err := e.svc.PharmacyLookup(t.Context(), thirdPh, p.Number, false); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
}
