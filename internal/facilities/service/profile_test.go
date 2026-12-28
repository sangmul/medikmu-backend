package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
	"github.com/sangmul/medikmu-backend/internal/facilities/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	fileA = "f0000000-0000-4000-8000-000000000001"
	fileB = "f0000000-0000-4000-8000-000000000002"
)

// fakeFiles knows a fixed set of ready files owned by "everyone".
type fakeFiles struct{ known map[string]bool }

func (f fakeFiles) check(ids []string) error {
	for _, id := range ids {
		if !f.known[id] {
			return domain.ErrFileNotFound
		}
	}
	return nil
}
func (f fakeFiles) CheckAttachable(_ context.Context, _, _, _ string, ids []string) error {
	return f.check(ids)
}
func (f fakeFiles) AttachToFacility(_ context.Context, _, _, _ string, ids []string) error {
	return f.check(ids)
}
func (f fakeFiles) DownloadURL(_ context.Context, _ authctx.Principal, id string) (string, error) {
	return "https://files.test/" + id, nil
}

func newFilesEnv() *env {
	e := newEnv()
	e.svc = service.New(e.store, e.audit, service.WithFiles(fakeFiles{known: map[string]bool{fileA: true, fileB: true}}))
	return e
}

func fieldErr(t *testing.T, err error, field, code string) {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || ve.Fields[field] == "" || ve.Code != code {
		t.Fatalf("want %q error on %q, got %v", code, field, err)
	}
}

func TestCreateFacility_KindRules(t *testing.T) {
	tests := []struct {
		name   string
		in     service.FacilityInput
		field  string
		wantOK bool
	}{
		{"clinic needs class", service.FacilityInput{Name: "Klinik A", Kind: "clinic"}, "clinic_class", false},
		{"pratama needs permit", service.FacilityInput{Name: "Klinik A", Kind: "clinic", ClinicClass: "pratama"}, "operating_permit_number", false},
		{"pratama with permit", service.FacilityInput{Name: "Klinik A", Kind: "clinic", ClinicClass: "pratama", OperatingPermitNumber: "IZ-1"}, "", true},
		{"specialties only utama", service.FacilityInput{Name: "Klinik A", Kind: "clinic", ClinicClass: "bersama", Specialties: []string{"Anak"}}, "specialties", false},
		{"utama specialties", service.FacilityInput{Name: "Klinik A", Kind: "clinic", ClinicClass: "utama", OperatingPermitNumber: "IZ-1", Specialties: []string{"Anak", "anak", "Bedah"}}, "", true},
		{"class on non clinic", service.FacilityInput{Name: "Dokter A", Kind: "solo_doctor", ClinicClass: "utama"}, "clinic_class", false},
		{"pharmacy needs sia", service.FacilityInput{Name: "Apotek A", Kind: "pharmacy"}, "sia_number", false},
		{"pharmacy ok", service.FacilityInput{Name: "Apotek A", Kind: "pharmacy", SIANumber: "SIA-1", APJName: "Apt. Budi"}, "", true},
		{"bad postal", service.FacilityInput{Name: "Dokter A", Kind: "solo_doctor", PostalCode: "123"}, "postal_code", false},
		{"bad email", service.FacilityInput{Name: "Dokter A", Kind: "solo_doctor", Email: "nope"}, "email", false},
		{"bad hospital class", service.FacilityInput{Name: "RS A", Kind: "hospital", HospitalClass: "Z"}, "hospital_class", false},
		{"bad facility code", service.FacilityInput{Name: "RS A", Kind: "hospital", FacilityCode: "12"}, "facility_code", false},
		{"hospital ok", service.FacilityInput{Name: "RS A", Kind: "hospital", HospitalClass: "B", FacilityCode: "3171012", Beds: 120, Departments: []string{"IGD"}}, "", true},
		{"hospital fields on clinic", service.FacilityInput{Name: "Klinik A", Kind: "clinic", ClinicClass: "bersama", Beds: 3}, "kind", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newFilesEnv()
			f, err := e.svc.CreateFacility(context.Background(), personal(e.store.AddUser("U", "u@example.com")), tt.in)
			if tt.wantOK {
				if err != nil {
					t.Fatal(err)
				}
				if f.VerificationStatus != domain.VerificationPending {
					t.Fatalf("new facility must be pending, got %q", f.VerificationStatus)
				}
				return
			}
			fieldErr(t, err, tt.field, "")
		})
	}
}

func TestCreateFacility_Documents(t *testing.T) {
	e := newFilesEnv()
	u := personal(e.store.AddUser("U", "u@example.com"))
	in := service.FacilityInput{Name: "Apotek A", Kind: "pharmacy", SIANumber: "SIA-1",
		Documents: []domain.Document{{Kind: "sia", FileID: fileA}}}
	f, err := e.svc.CreateFacility(context.Background(), u, in)
	if err != nil || len(f.Documents) != 1 || f.Documents[0].FileID != fileA {
		t.Fatalf("documents not saved: %v %+v", err, f.Documents)
	}
	in.Documents = []domain.Document{{Kind: "sia", FileID: "f0000000-0000-4000-8000-0000000000ff"}}
	if _, err := e.svc.CreateFacility(context.Background(), u, in); !errors.Is(err, domain.ErrFileNotFound) {
		t.Fatalf("unknown file: want ErrFileNotFound, got %v", err)
	}
	in.Documents = []domain.Document{{Kind: "passport", FileID: fileA}}
	fieldErr(t, mustErr(e.svc.CreateFacility(context.Background(), u, in)), "documents[0].kind", "")
}

func mustErr(_ domain.Facility, err error) error { return err }

func TestUpdateCurrent_ProfileLogoAndImmutables(t *testing.T) {
	e := newFilesEnv()
	ctx := context.Background()
	owner := e.store.AddUser("Dr. Owner", "owner@example.com")
	f, err := e.svc.CreateFacility(ctx, personal(owner), service.FacilityInput{Name: "Klinik Utama", Kind: "clinic", ClinicClass: "utama", OperatingPermitNumber: "IZ-1"})
	if err != nil {
		t.Fatal(err)
	}
	admin := inFacility(owner, f.ID, domain.RoleAdmin)

	_, err = e.svc.UpdateCurrent(ctx, admin, service.FacilityInput{Name: "Klinik Utama", ClinicClass: "pratama", OperatingPermitNumber: "IZ-1"})
	fieldErr(t, err, "clinic_class", "immutable_field")

	got, err := e.svc.UpdateCurrent(ctx, admin, service.FacilityInput{Name: "Klinik Utama 2", OperatingPermitNumber: "IZ-2", City: "Bandung", PostalCode: "40111",
		PICName: "dr. Ani", Services: []string{"UGD", "Laboratorium"}, LogoFileID: fileA})
	if err != nil {
		t.Fatal(err)
	}
	if got.City != "Bandung" || got.PICName != "dr. Ani" || len(got.Services) != 2 || got.LogoFileID != fileA || got.LogoURL == "" {
		t.Fatalf("profile not saved: %+v", got)
	}
	if _, err := e.svc.UpdateCurrent(ctx, admin, service.FacilityInput{Name: "Klinik Utama 2", OperatingPermitNumber: "IZ-2", LogoFileID: "f0000000-0000-4000-8000-0000000000ff"}); !errors.Is(err, domain.ErrFileNotFound) {
		t.Fatalf("unknown logo: want ErrFileNotFound, got %v", err)
	}
	// An empty logo removes it.
	got, err = e.svc.UpdateCurrent(ctx, admin, service.FacilityInput{Name: "Klinik Utama 2", OperatingPermitNumber: "IZ-2"})
	if err != nil || got.LogoFileID != "" || got.LogoURL != "" {
		t.Fatalf("logo not removed: %v %+v", err, got)
	}
	// A utama clinic keeps its permit number.
	_, err = e.svc.UpdateCurrent(ctx, admin, service.FacilityInput{Name: "Klinik Utama 2"})
	fieldErr(t, err, "operating_permit_number", "")
}

func TestSettings(t *testing.T) {
	e := newFilesEnv()
	ctx := context.Background()
	owner := e.store.AddUser("Dr. Owner", "owner@example.com")
	bersama, _ := e.svc.CreateFacility(ctx, personal(owner), clinic())
	utama, err := e.svc.CreateFacility(ctx, personal(owner), service.FacilityInput{Name: "Klinik Utama", Kind: "clinic", ClinicClass: "utama", OperatingPermitNumber: "IZ-1"})
	if err != nil {
		t.Fatal(err)
	}
	adminB := inFacility(owner, bersama.ID, domain.RoleAdmin)
	adminU := inFacility(owner, utama.ID, domain.RoleAdmin)

	def, err := e.svc.Settings(ctx, adminU)
	if err != nil || def.PharmacyBilling != "separate" || !def.AcceptedPayments.Cash || def.AcceptedPayments.Insurance {
		t.Fatalf("defaults: %v %+v", err, def)
	}

	in := domain.DefaultSettings()
	in.PharmacyBilling = "combined"
	if _, err := e.svc.UpdateSettings(ctx, adminB, in); err == nil {
		t.Fatal("combined billing must be refused for a bersama clinic")
	} else {
		fieldErr(t, err, "pharmacy_billing", "not_applicable")
	}
	saved, err := e.svc.UpdateSettings(ctx, adminU, in)
	if err != nil || saved.PharmacyBilling != "combined" {
		t.Fatalf("utama combined: %v %+v", err, saved)
	}
	if got, _ := e.svc.Settings(ctx, adminU); got.PharmacyBilling != "combined" {
		t.Fatalf("not persisted: %+v", got)
	}
	// Tenant isolation: the other facility is unaffected.
	if got, _ := e.svc.Settings(ctx, adminB); got.PharmacyBilling != "separate" {
		t.Fatalf("settings leaked across facilities: %+v", got)
	}

	none := domain.Settings{PharmacyBilling: "separate"}
	_, err = e.svc.UpdateSettings(ctx, adminU, none)
	fieldErr(t, err, "accepted_payments", "no_payment_method")

	bad := domain.DefaultSettings()
	bad.PharmacyBilling = "weird"
	_, err = e.svc.UpdateSettings(ctx, adminU, bad)
	fieldErr(t, err, "pharmacy_billing", "")

	nurse := inFacility(e.store.AddUser("N", "n@example.com"), utama.ID, domain.RoleNurse)
	if _, err := e.svc.UpdateSettings(ctx, nurse, in); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse update: want ErrForbidden, got %v", err)
	}
	if _, err := e.svc.Settings(ctx, nurse); err != nil {
		t.Fatalf("staff may read settings: %v", err)
	}
	found := false
	for _, a := range e.audit.Actions() {
		found = found || a == "facility.settings.update"
	}
	if !found {
		t.Fatal("settings change must be audited")
	}
}

func TestAcceptInvite_Credentials(t *testing.T) {
	e := newFilesEnv()
	admin, _ := e.setup(t)
	ctx := context.Background()

	invite := func(email, role string) (string, string) {
		res, err := e.svc.Invite(ctx, admin, email, role)
		if err != nil {
			t.Fatal(err)
		}
		return res.Token, e.store.AddUser("Staff", email)
	}
	tok, doc := invite("doc@example.com", domain.RoleDoctor)
	_, err := e.svc.AcceptInvite(ctx, personal(doc), tok, &domain.Credentials{STRNumber: "123"})
	fieldErr(t, err, "credentials.str_number", "")
	if e.store.Role(admin.FacilityID, doc) != "" {
		t.Fatal("invite must not be consumed when credentials are invalid")
	}
	if _, err := e.svc.AcceptInvite(ctx, personal(doc), tok, &domain.Credentials{STRNumber: "1234567890123456", SIPExpiry: "2030-01-31"}); err != nil {
		t.Fatal(err)
	}
	if c := e.store.Credentials(doc); c.STRNumber != "1234567890123456" || c.SIPExpiry != "2030-01-31" {
		t.Fatalf("credentials not saved: %+v", c)
	}

	tok, ph := invite("apt@example.com", domain.RolePharmacist)
	// A pharmacist cannot skip the credentials: no body at all is the same as an empty STRA.
	_, err = e.svc.AcceptInvite(ctx, personal(ph), tok, nil)
	fieldErr(t, err, "credentials.stra_number", "")
	if e.store.Role(admin.FacilityID, ph) != "" {
		t.Fatal("invite must not be consumed without a STRA")
	}
	_, err = e.svc.AcceptInvite(ctx, personal(ph), tok, &domain.Credentials{STRANumber: "12345"})
	fieldErr(t, err, "credentials.stra_number", "")
	if _, err := e.svc.AcceptInvite(ctx, personal(ph), tok, &domain.Credentials{STRANumber: "1234567890"}); err != nil {
		t.Fatal(err)
	}
	for _, a := range e.audit.Entries {
		if containsAny(a.Action+a.Resource+a.ResourceID, "1234567890") {
			t.Fatalf("audit must hold IDs only: %+v", a)
		}
	}
}

func TestAdminIDs(t *testing.T) {
	e := newEnv()
	admin, fid := e.setup(t)
	ids, err := e.svc.AdminIDs(context.Background(), fid)
	if err != nil || len(ids) != 1 || ids[0] != admin.UserID {
		t.Fatalf("admins: %v %v", err, ids)
	}
	if ids, err := e.svc.AdminIDs(context.Background(), "b0000000-0000-4000-8000-0000000000ff"); err != nil || len(ids) != 0 {
		t.Fatalf("unknown facility: %v %v", err, ids)
	}
}

func TestUpdateCurrent_Timezone(t *testing.T) {
	e := newFilesEnv()
	ctx := context.Background()
	owner := e.store.AddUser("Dr. Owner", "owner@example.com")
	f, err := e.svc.CreateFacility(ctx, personal(owner), clinic())
	if err != nil {
		t.Fatal(err)
	}
	if f.Timezone != domain.DefaultTimezone {
		t.Fatalf("new facility timezone: %q", f.Timezone)
	}
	admin := inFacility(owner, f.ID, domain.RoleAdmin)
	base := service.FacilityInput{Name: f.Name}

	got, err := e.svc.UpdateCurrent(ctx, admin, base) // omitted keeps the current one
	if err != nil || got.Timezone != domain.DefaultTimezone {
		t.Fatalf("omitted timezone: %v %q", err, got.Timezone)
	}
	base.Timezone = "Asia/Makassar"
	got, err = e.svc.UpdateCurrent(ctx, admin, base)
	if err != nil || got.Timezone != "Asia/Makassar" {
		t.Fatalf("set timezone: %v %q", err, got.Timezone)
	}
	for _, bad := range []string{"Mars/Phobos", "Local", "../etc"} {
		base.Timezone = bad
		_, err = e.svc.UpdateCurrent(ctx, admin, base)
		fieldErr(t, err, "timezone", "")
	}
}

func TestUpdateCurrent_SpecialtiesHospitalClassBeds(t *testing.T) {
	e := newFilesEnv()
	ctx := context.Background()
	owner := e.store.AddUser("Dr. Owner", "owner@example.com")
	utama, err := e.svc.CreateFacility(ctx, personal(owner), service.FacilityInput{Name: "Klinik Utama", Kind: "clinic", ClinicClass: "utama",
		OperatingPermitNumber: "IZ-1", Specialties: []string{"Anak"}})
	if err != nil {
		t.Fatal(err)
	}
	hospital, err := e.svc.CreateFacility(ctx, personal(owner), service.FacilityInput{Name: "RS Sehat", Kind: "hospital", HospitalClass: "C", Beds: 50})
	if err != nil {
		t.Fatal(err)
	}
	bersama, err := e.svc.CreateFacility(ctx, personal(owner), clinic())
	if err != nil {
		t.Fatal(err)
	}
	adminU := inFacility(owner, utama.ID, domain.RoleAdmin)
	adminH := inFacility(owner, hospital.ID, domain.RoleAdmin)
	adminB := inFacility(owner, bersama.ID, domain.RoleAdmin)

	// Absent fields keep what is stored.
	got, err := e.svc.UpdateCurrent(ctx, adminU, service.FacilityInput{Name: "Klinik Utama", OperatingPermitNumber: "IZ-1"})
	if err != nil || len(got.Specialties) != 1 {
		t.Fatalf("keep specialties: %v %+v", err, got.Specialties)
	}
	got, err = e.svc.UpdateCurrent(ctx, adminU, service.FacilityInput{Name: "Klinik Utama", OperatingPermitNumber: "IZ-1",
		Specialties: []string{" Anak ", "Bedah", "anak"}})
	if err != nil || len(got.Specialties) != 2 || got.Specialties[1] != "Bedah" {
		t.Fatalf("replace specialties: %v %+v", err, got.Specialties)
	}
	got, err = e.svc.UpdateCurrent(ctx, adminU, service.FacilityInput{Name: "Klinik Utama", OperatingPermitNumber: "IZ-1", Specialties: []string{}})
	if err != nil || len(got.Specialties) != 0 {
		t.Fatalf("clear specialties: %v %+v", err, got.Specialties)
	}

	tests := []struct {
		name  string
		who   authctx.Principal
		in    service.FacilityInput
		field string // empty: must succeed
	}{
		{"specialties on a bersama clinic", adminB, service.FacilityInput{Name: "Klinik Sehat Bersama", Specialties: []string{"Anak"}}, "specialties"},
		{"too many specialties", adminU, service.FacilityInput{Name: "Klinik Utama", OperatingPermitNumber: "IZ-1", Specialties: make([]string, 31)}, "specialties"},
		{"bad hospital class", adminH, service.FacilityInput{Name: "RS Sehat", HospitalClass: "Z"}, "hospital_class"},
		{"hospital class on a clinic", adminU, service.FacilityInput{Name: "Klinik Utama", OperatingPermitNumber: "IZ-1", HospitalClass: "A"}, "hospital_class"},
		{"negative beds", adminH, service.FacilityInput{Name: "RS Sehat", Beds: -1, BedsSet: true}, "beds"},
		{"too many beds", adminH, service.FacilityInput{Name: "RS Sehat", Beds: 10001, BedsSet: true}, "beds"},
		{"beds on a clinic", adminU, service.FacilityInput{Name: "Klinik Utama", OperatingPermitNumber: "IZ-1", Beds: 5, BedsSet: true}, "beds"},
		{"hospital class and beds", adminH, service.FacilityInput{Name: "RS Sehat", HospitalClass: "B", Beds: 120, BedsSet: true}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := e.svc.UpdateCurrent(ctx, tc.who, tc.in)
			if tc.field != "" {
				fieldErr(t, err, tc.field, "")
				return
			}
			if err != nil || got.HospitalClass != "B" || got.Beds != 120 {
				t.Fatalf("%v %+v", err, got)
			}
		})
	}
	// Omitted beds/class keep the stored hospital values.
	got, err = e.svc.UpdateCurrent(ctx, adminH, service.FacilityInput{Name: "RS Sehat Baru"})
	if err != nil || got.HospitalClass != "B" || got.Beds != 120 {
		t.Fatalf("keep hospital fields: %v %+v", err, got)
	}
	// Zero beds is a real value when sent.
	if got, err = e.svc.UpdateCurrent(ctx, adminH, service.FacilityInput{Name: "RS Sehat Baru", BedsSet: true}); err != nil || got.Beds != 0 {
		t.Fatalf("zero beds: %v %+v", err, got)
	}
}

func TestPatchSettings(t *testing.T) {
	e := newFilesEnv()
	ctx := context.Background()
	owner := e.store.AddUser("Dr. Owner", "owner@example.com")
	bersama, _ := e.svc.CreateFacility(ctx, personal(owner), clinic())
	utama, err := e.svc.CreateFacility(ctx, personal(owner), service.FacilityInput{Name: "Klinik Utama", Kind: "clinic", ClinicClass: "utama", OperatingPermitNumber: "IZ-1"})
	if err != nil {
		t.Fatal(err)
	}
	adminB := inFacility(owner, bersama.ID, domain.RoleAdmin)
	adminU := inFacility(owner, utama.ID, domain.RoleAdmin)
	yes, no, combined, weird := true, false, "combined", "weird"

	// One field changes; everything else keeps its default.
	got, err := e.svc.PatchSettings(ctx, adminU, domain.SettingsPatch{PharmacistRequired: &yes})
	def := domain.DefaultSettings()
	if err != nil || !got.PharmacistRequired || got.PharmacyBilling != def.PharmacyBilling || got.AcceptedPayments != def.AcceptedPayments {
		t.Fatalf("patch one field: %v %+v", err, got)
	}
	got, err = e.svc.PatchSettings(ctx, adminU, domain.SettingsPatch{PharmacyBilling: &combined, PayQRIS: &yes})
	if err != nil || got.PharmacyBilling != "combined" || !got.AcceptedPayments.QRIS || !got.AcceptedPayments.Cash || !got.PharmacistRequired {
		t.Fatalf("patch merge: %v %+v", err, got)
	}

	tests := []struct {
		name  string
		who   authctx.Principal
		patch domain.SettingsPatch
		field string
		code  string
	}{
		{"unknown billing", adminU, domain.SettingsPatch{PharmacyBilling: &weird}, "pharmacy_billing", ""},
		{"combined on bersama", adminB, domain.SettingsPatch{PharmacyBilling: &combined}, "pharmacy_billing", "not_applicable"},
		{"accepts prescriptions on a clinic", adminU, domain.SettingsPatch{AcceptsPrescriptions: &yes}, "accepts_prescriptions", "not_applicable"},
		{"all payments off", adminU, domain.SettingsPatch{PayCash: &no, PayQRIS: &no, PayCard: &no, PayBPJS: &no, PayInsured: &no}, "accepted_payments", "no_payment_method"},
		{"empty patch", adminU, domain.SettingsPatch{}, "body", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.PatchSettings(ctx, tc.who, tc.patch)
			fieldErr(t, err, tc.field, tc.code)
		})
	}
	nurse := inFacility(e.store.AddUser("N", "n@example.com"), utama.ID, domain.RoleNurse)
	if _, err := e.svc.PatchSettings(ctx, nurse, domain.SettingsPatch{PharmacistRequired: &no}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse: want ErrForbidden, got %v", err)
	}
	// The other facility is untouched and the change was audited.
	if st, _ := e.svc.Settings(ctx, adminB); st.PharmacyBilling != "separate" || st.PharmacistRequired {
		t.Fatalf("leaked across facilities: %+v", st)
	}
	n := 0
	for _, a := range e.audit.Actions() {
		if a == "facility.settings.update" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want 2 settings audit rows, got %d", n)
	}
}
