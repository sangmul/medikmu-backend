package service_test

import (
	"context"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/patients/patientstest"
	"github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
)

// Exists is the port the records module scopes a patient id with: facility scoped, no audit row, and no error for a
// patient that is merely absent.
func TestExists(t *testing.T) {
	st, au := patientstest.NewMemStore(), &audit.Memory{}
	svc := service.New(st, au)
	ctx := context.Background()
	p, err := svc.Create(ctx, who(facA, "staff"), adult())
	if err != nil {
		t.Fatal(err)
	}
	au.Entries = nil
	for name, tc := range map[string]struct {
		facility, id string
		want         bool
	}{
		"own facility":   {facA, p.ID, true},
		"other facility": {facB, p.ID, false},
		"unknown":        {facA, "00000000-0000-4000-8000-000000000000", false},
		"not a uuid":     {facA, "nope", false},
	} {
		got, err := svc.Exists(ctx, tc.facility, tc.id)
		if err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", name, got, err, tc.want)
		}
	}
	if len(au.Entries) != 0 {
		t.Errorf("Exists must not write audit rows: %v", au.Actions())
	}
}
