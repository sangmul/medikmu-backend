package store_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
)

func TestProfileRoundTripAndPharmacyKind(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	owner := addUser(t, pool, "Owner", "owner@example.com")

	f, err := st.CreateFacility(ctx, domain.Facility{
		Name: "Klinik Utama", Kind: "clinic", ClinicClass: "utama", Email: "info@klinik.test", City: "Bandung", PostalCode: "40111",
		OperatingPermitNumber: "IZ-1", PICName: "dr. Ani", PICSIPNumber: "SIP-9", Services: []string{"UGD", "Lab"},
		Specialties: []string{"Anak"}, CreatedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.VerificationStatus != domain.VerificationPending {
		t.Fatalf("new facility must be pending: %q", f.VerificationStatus)
	}
	got, err := st.FacilityByID(ctx, f.ID)
	if err != nil || got.ClinicClass != "utama" || got.City != "Bandung" || got.PICName != "dr. Ani" ||
		!reflect.DeepEqual(got.Services, []string{"UGD", "Lab"}) || !reflect.DeepEqual(got.Specialties, []string{"Anak"}) {
		t.Fatalf("round trip: %v %+v", err, got)
	}

	if _, err := st.CreateFacility(ctx, domain.Facility{Name: "Apotek Sehat", Kind: "pharmacy", SIANumber: "SIA-1", APJName: "Apt. Budi", CreatedBy: owner}); err != nil {
		t.Fatalf("pharmacy kind: %v", err)
	}

	got.Name, got.City, got.Services, got.Specialties = "Klinik Utama 2", "Jakarta", []string{"UGD"}, []string{"Anak", "Bedah"}
	if _, err := st.UpdateFacility(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, _ := st.FacilityByID(ctx, f.ID)
	if again.Name != "Klinik Utama 2" || again.City != "Jakarta" || again.ClinicClass != "utama" || len(again.Services) != 1 || !reflect.DeepEqual(again.Specialties, []string{"Anak", "Bedah"}) {
		t.Fatalf("update: %+v", again)
	}
}

func TestDocumentsAndSettingsAreTenantScoped(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	owner := addUser(t, pool, "Owner", "owner@example.com")
	a, b := newFacility(t, st, owner), newFacility(t, st, owner)

	fileID := "f0000000-0000-4000-8000-000000000001"
	if _, err := pool.Exec(ctx, `INSERT INTO files (id, owner_user_id, purpose, file_name, content_type, size_bytes, sha256, storage_key, status)
		VALUES ($1, $2, 'permit_document', 'izin.pdf', 'application/pdf', 10, repeat('a', 64), 'k1', 'ready')`, fileID, owner); err != nil {
		t.Fatal(err)
	}
	if err := st.AddDocuments(ctx, a.ID, []domain.Document{{Kind: "operating_permit", FileID: fileID}}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddDocuments(ctx, a.ID, []domain.Document{{Kind: "operating_permit", FileID: fileID}}); err != nil {
		t.Fatalf("adding the same document twice must be harmless: %v", err)
	}
	ga, _ := st.FacilityByID(ctx, a.ID)
	gb, _ := st.FacilityByID(ctx, b.ID)
	if len(ga.Documents) != 1 || len(gb.Documents) != 0 {
		t.Fatalf("documents leaked across facilities: a=%v b=%v", ga.Documents, gb.Documents)
	}

	if _, ok, err := st.Settings(ctx, a.ID); err != nil || ok {
		t.Fatalf("no settings yet: ok=%v err=%v", ok, err)
	}
	in := domain.DefaultSettings()
	in.PharmacyBilling, in.PharmacistRequired = "combined", true
	in.AcceptedPayments.Insurance = true
	if _, err := st.SaveSettings(ctx, a.ID, owner, in); err != nil {
		t.Fatal(err)
	}
	in.PharmacyBilling = "separate"
	if _, err := st.SaveSettings(ctx, a.ID, owner, in); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	sa, ok, _ := st.Settings(ctx, a.ID)
	if !ok || sa.PharmacyBilling != "separate" || !sa.PharmacistRequired || !sa.AcceptedPayments.Insurance || sa.UpdatedAt.IsZero() {
		t.Fatalf("settings round trip: %+v", sa)
	}
	if _, ok, _ := st.Settings(ctx, b.ID); ok {
		t.Fatal("settings leaked across facilities")
	}
}

func TestSaveCredentials_MergesAndKeepsExisting(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u := addUser(t, pool, "Dokter", "dokter@example.com")
	if err := st.SaveCredentials(ctx, u, domain.Credentials{STRNumber: "1234567890123456", STRExpiry: "2030-01-31"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCredentials(ctx, u, domain.Credentials{SIPNumber: "SIP-1"}); err != nil {
		t.Fatal(err)
	}
	var str, sip string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(str_number,''), COALESCE(sip_number,'') FROM practitioner_credentials WHERE user_id = $1`, u).Scan(&str, &sip); err != nil {
		t.Fatal(err)
	}
	if str != "1234567890123456" || sip != "SIP-1" {
		t.Fatalf("second save must keep earlier values: str=%q sip=%q", str, sip)
	}
}

func TestTimezoneDefaultAndUpdate(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	owner := addUser(t, pool, "Owner", "owner@example.com")
	f := newFacility(t, st, owner)
	if f.Timezone != "Asia/Jakarta" {
		t.Fatalf("default timezone: %q", f.Timezone)
	}
	f.Timezone = "Asia/Jayapura"
	if _, err := st.UpdateFacility(ctx, f); err != nil {
		t.Fatal(err)
	}
	got, _ := st.FacilityByID(ctx, f.ID)
	if got.Timezone != "Asia/Jayapura" {
		t.Fatalf("timezone not saved: %q", got.Timezone)
	}
}

func TestUpdateFacilityHospitalClassAndBeds(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	owner := addUser(t, pool, "Owner", "owner@example.com")
	h, err := st.CreateFacility(ctx, domain.Facility{Name: "RS Sehat", Kind: "hospital", HospitalClass: "C", Beds: 50, CreatedBy: owner})
	if err != nil {
		t.Fatal(err)
	}
	h.HospitalClass, h.Beds = "B", 0
	if _, err := st.UpdateFacility(ctx, h); err != nil {
		t.Fatal(err)
	}
	got, _ := st.FacilityByID(ctx, h.ID)
	if got.HospitalClass != "B" || got.Beds != 0 {
		t.Fatalf("hospital fields: %+v", got)
	}
}
