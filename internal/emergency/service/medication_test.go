package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/emergency/service"
)

const prodID = "0192b000-0000-7000-8000-000000000022"

type fakePharm struct {
	enabled bool
	prod    domain.Product
	prodErr error
	witness error
	useErr  error
	used    int
}

func (f *fakePharm) Enabled(context.Context, string) (bool, error) { return f.enabled, nil }
func (f *fakePharm) Product(context.Context, string, string) (domain.Product, error) {
	return f.prod, f.prodErr
}
func (f *fakePharm) CheckWitness(context.Context, string, string, string) error { return f.witness }
func (f *fakePharm) Use(context.Context, string, string, domain.StockUse) ([]domain.Allocation, error) {
	f.used++
	return nil, f.useErr
}
func (f *fakePharm) Return(context.Context, string, string, domain.StockReturn) error { return nil }
func (f *fakePharm) Stock(context.Context, string) ([]domain.StockRow, error)         { return nil, nil }

type fakeMed struct{ domain.MedStore }

type fakeTx struct{ domain.MedTx }

func (fakeTx) Case() domain.CaseLock {
	return domain.CaseLock{ID: caseID, Number: "ER-26-001", Status: domain.InTreatment, SeenAt: &now}
}
func (fakeTx) Insert(_ context.Context, m domain.NewMedication) (domain.Medication, error) {
	return domain.Medication{ID: "m1", Name: m.Name}, nil
}
func (fakeTx) AddNote(context.Context, domain.Note) error { return nil }

func (fakeMed) InTx(ctx context.Context, _, _ string, fn func(context.Context, domain.MedTx) error) error {
	return fn(ctx, fakeTx{})
}

type fakeBill struct{ domain.Billing }

func (fakeBill) Covered(context.Context, domain.Actor, string) (bool, error) { return false, nil }

func medSvc(c domain.Case, p *fakePharm) (*service.Service, *fakeAudit) {
	au := &fakeAudit{}
	st := &fakeStore{c: c}
	return service.New(st, fakePatients{}, fakeStaff{}, au, service.WithClock(func() time.Time { return now }), service.WithMedication(fakeMed{}, p, fakeBill{})), au
}

func TestGiveMedicationCheckOrder(t *testing.T) {
	seen := now.Add(-time.Hour)
	ok := domain.Case{ID: caseID, Status: domain.InTreatment, SeenAt: &seen}
	ctrl := domain.Product{ID: prodID, Name: "Morphine", Unit: "vial", Price: 75000, Controlled: true}
	plain := domain.Product{ID: prodID, Name: "Paracetamol", Unit: "bottle", Price: 5000}
	me := who("nurse").UserID
	tests := []struct {
		name string
		c    domain.Case
		p    *fakePharm
		in   service.GiveInput
		want error
	}{
		{"no clinic pharmacy before closed", domain.Case{ID: caseID, Status: domain.Discharged}, &fakePharm{}, service.GiveInput{}, domain.ErrNoClinicPharmacy},
		{"closed before not seen", domain.Case{ID: caseID, Status: domain.Discharged}, &fakePharm{enabled: true}, service.GiveInput{}, domain.ErrCaseClosed},
		{"not seen before qty", domain.Case{ID: caseID, Status: domain.Waiting}, &fakePharm{enabled: true}, service.GiveInput{}, domain.ErrNotSeen},
		{"qty before product", ok, &fakePharm{enabled: true, prodErr: domain.ErrProductNotFound}, service.GiveInput{ProductID: prodID}, nil},
		{"product not found", ok, &fakePharm{enabled: true, prodErr: domain.ErrProductNotFound}, service.GiveInput{ProductID: prodID, Qty: 1}, domain.ErrProductNotFound},
		{"witness required", ok, &fakePharm{enabled: true, prod: ctrl}, service.GiveInput{ProductID: prodID, Qty: 1}, domain.ErrWitnessRequired},
		{"witness is giver", ok, &fakePharm{enabled: true, prod: ctrl}, service.GiveInput{ProductID: prodID, Qty: 1, WitnessID: me}, domain.ErrWitnessSame},
		{"witness invalid", ok, &fakePharm{enabled: true, prod: ctrl, witness: domain.ErrWitnessInvalid}, service.GiveInput{ProductID: prodID, Qty: 1, WitnessID: "0192f000-0000-7000-8000-000000000031"}, domain.ErrWitnessInvalid},
		{"shortage before price", ok, &fakePharm{enabled: true, prod: domain.Product{ID: prodID, Unit: "vial"}, useErr: &domain.StockError{Have: 0}}, service.GiveInput{ProductID: prodID, Qty: 1, Charge: true}, &domain.StockError{}},
		{"no price", ok, &fakePharm{enabled: true, prod: domain.Product{ID: prodID, Unit: "vial"}}, service.GiveInput{ProductID: prodID, Qty: 1, Charge: true}, domain.ErrNoPrice},
		{"plain medicine needs no witness", ok, &fakePharm{enabled: true, prod: plain}, service.GiveInput{ProductID: prodID, Qty: 2}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := medSvc(tt.c, tt.p)
			_, err := s.GiveMedication(context.Background(), who("nurse"), caseID, tt.in)
			var short *domain.StockError
			switch {
			case tt.name == "qty before product":
				var ve *domain.ValidationError
				if !errors.As(err, &ve) || tt.p.used != 0 {
					t.Fatalf("got %v", err)
				}
			case errors.As(tt.want, &short):
				if !errors.As(err, &short) {
					t.Fatalf("got %v", err)
				}
			case !errors.Is(err, tt.want):
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestGiveMedicationRolesAndAudit(t *testing.T) {
	seen := now.Add(-time.Hour)
	c := domain.Case{ID: caseID, Status: domain.InTreatment, SeenAt: &seen}
	for _, role := range []string{"admin", "staff", "finance", "pharmacist"} {
		s, _ := medSvc(c, &fakePharm{enabled: true, prod: domain.Product{ID: prodID, Unit: "bottle"}})
		if _, err := s.GiveMedication(context.Background(), who(role), caseID, service.GiveInput{ProductID: prodID, Qty: 1}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", role, err)
		}
	}
	s, au := medSvc(c, &fakePharm{enabled: true, prod: domain.Product{ID: prodID, Unit: "bottle"}})
	if _, err := s.GiveMedication(context.Background(), who("doctor"), caseID, service.GiveInput{ProductID: prodID, Qty: 1}); err != nil {
		t.Fatal(err)
	}
	if a := au.actions(); len(a) != 1 || a[0] != "emergency.medication.given" {
		t.Errorf("audit: %v", a)
	}
	// Not wired: the endpoints answer ErrUnavailable, never panic.
	bare, _ := newSvc(&fakeStore{c: c}, fakePatients{})
	if _, err := bare.GiveMedication(context.Background(), who("nurse"), caseID, service.GiveInput{}); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("unwired: %v", err)
	}
}

func (fakeMed) AttendedByID(context.Context, string, string) (string, error) { return "", nil }
