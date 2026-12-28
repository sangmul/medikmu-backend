package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	authdomain "github.com/sangmul/medikmu-backend/internal/auth/domain"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	dashboardstore "github.com/sangmul/medikmu-backend/internal/dashboard/store"
	doctorshttp "github.com/sangmul/medikmu-backend/internal/doctors/http"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	facilitiesdomain "github.com/sangmul/medikmu-backend/internal/facilities/domain"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestSoloOwnerActsAsAdminAndDoctorEndToEnd wires real auth and facilities stores: the creator of a solo practice holds an admin and a
// doctor membership (ADR 0010), picks the acting role on switch-facility, keeps it across refresh, and shows up as a doctor in the
// directory of their own facility only.
func TestSoloOwnerActsAsAdminAndDoctorEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	authSvc, err := authservice.New(authstore.New(pool), authservice.Config{
		JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: 15 * time.Minute, RefreshTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	au := &audit.Memory{}
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), au)
	srv := httpx.NewRouter(config.Config{}, doctorshttp.New(doctorsSvc, authSvc.VerifyAccessToken).Mount)
	fstore := facilitiesstore.New(pool)

	register := func(email string) (authdomain.TokenPair, string) {
		pair, err := authSvc.Register(ctx, authservice.RegisterInput{Email: email, Password: "correct-horse-battery", FullName: "dr. " + email})
		if err != nil {
			t.Fatal(err)
		}
		p, _ := authSvc.VerifyAccessToken(pair.AccessToken)
		return pair, p.UserID
	}
	owner, ownerID := register("owner@solo.test")
	other, otherID := register("other@clinic.test")
	solo, err := fstore.CreateFacility(ctx, facilitiesdomain.Facility{Name: "Praktik dr. Owner", Kind: facilitiesdomain.KindSoloDoctor, CreatedBy: ownerID})
	if err != nil {
		t.Fatal(err)
	}
	clinic, err := fstore.CreateFacility(ctx, facilitiesdomain.Facility{Name: "Klinik Lain", Kind: "clinic", CreatedBy: otherID})
	if err != nil {
		t.Fatal(err)
	}

	me, err := authSvc.Me(ctx, ownerID)
	if err != nil || len(me.Memberships) != 2 || me.Memberships[0].Role != "admin" || me.Memberships[1].Role != "doctor" {
		t.Fatalf("/me must list admin then doctor: %v %+v", err, me.Memberships)
	}
	if me, _ := authSvc.Me(ctx, otherID); len(me.Memberships) != 1 {
		t.Fatalf("a clinic creator has one membership: %+v", me.Memberships)
	}

	// Default session: admin, as before. Acting as admin the signing PIN is refused.
	asAdmin, err := authSvc.SwitchFacilityAs(ctx, ownerID, owner.RefreshToken, solo.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	adminWho, _ := authSvc.VerifyAccessToken(asAdmin.AccessToken)
	if adminWho.Role != "admin" {
		t.Fatalf("default role: %+v", adminWho)
	}
	if err := authSvc.SetSigningPin(ctx, adminWho, "739152", "correct-horse-battery"); !errors.Is(err, authdomain.ErrForbidden) {
		t.Fatalf("admin session must not set a signing PIN: %v", err)
	}

	// The doctor role: signing PIN works, the owner is in their own directory (also seen by the admin session).
	asDoctor, err := authSvc.SwitchFacilityAs(ctx, ownerID, asAdmin.RefreshToken, solo.ID, "doctor")
	if err != nil {
		t.Fatal(err)
	}
	docWho, _ := authSvc.VerifyAccessToken(asDoctor.AccessToken)
	if docWho.Role != "doctor" || docWho.FacilityID != solo.ID {
		t.Fatalf("doctor session: %+v", docWho)
	}
	if err := authSvc.SetSigningPin(ctx, docWho, "739152", "correct-horse-battery"); err != nil {
		t.Fatalf("doctor session sets the PIN: %v", err)
	}
	list := func(token string) []string {
		req := httptest.NewRequest("GET", "/api/v1/doctors", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("GET /doctors: %d %s", rec.Code, rec.Body)
		}
		var body struct {
			Data []struct {
				UserID string `json:"user_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, d := range body.Data {
			ids = append(ids, d.UserID)
		}
		return ids
	}
	if ids := list(asDoctor.AccessToken); len(ids) != 1 || ids[0] != ownerID {
		t.Fatalf("doctor directory of the solo practice: %v", ids)
	}
	if ids := list(asAdmin.AccessToken); len(ids) != 1 || ids[0] != ownerID {
		t.Fatalf("admin session sees the same directory: %v", ids)
	}
	// The dashboard asks the membership, not the facility kind.
	if ok, err := dashboardstore.New(pool).IsDoctor(ctx, solo.ID, ownerID); err != nil || !ok {
		t.Fatalf("IsDoctor: %v %v", ok, err)
	}
	if ok, _ := dashboardstore.New(pool).IsDoctor(ctx, clinic.ID, otherID); ok {
		t.Fatal("a clinic admin is not a doctor")
	}

	// The chosen role survives refresh.
	next, err := authSvc.Refresh(ctx, asDoctor.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := authSvc.VerifyAccessToken(next.AccessToken); w.Role != "doctor" {
		t.Fatalf("refresh kept %q", w.Role)
	}

	// Tenant isolation: neither role opens another facility, and a clinic admin cannot pick doctor.
	if _, err := authSvc.SwitchFacilityAs(ctx, ownerID, next.RefreshToken, clinic.ID, "doctor"); !errors.Is(err, authdomain.ErrForbidden) {
		t.Fatalf("owner into a foreign clinic: %v", err)
	}
	if _, err := authSvc.SwitchFacilityAs(ctx, otherID, other.RefreshToken, clinic.ID, "doctor"); !errors.Is(err, authdomain.ErrForbidden) {
		t.Fatalf("clinic admin cannot act as doctor: %v", err)
	}
	if ids := list(mustToken(t, authSvc, otherID, other.RefreshToken, clinic.ID)); len(ids) != 0 {
		t.Fatalf("clinic directory must not contain the solo owner: %v", ids)
	}

	// Database guard: a second role is refused in a clinic, and in a solo practice for anything but the admin+doctor pair.
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, otherID, clinic.ID); err == nil {
		t.Fatal("a clinic admin must not get a second membership")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'nurse')`, ownerID, solo.ID); err == nil {
		t.Fatal("a solo owner must not get a third membership")
	}
	// Team: one row for the owner with both roles; removing the last admin is still refused with two rows.
	members, err := fstore.Members(ctx, solo.ID)
	if err != nil || len(members) != 1 || strings.Join(members[0].Roles, ",") != "admin,doctor" || members[0].Role != "admin" {
		t.Fatalf("team: %v %+v", err, members)
	}
	if err := fstore.RemoveMember(ctx, solo.ID, ownerID); !errors.Is(err, facilitiesdomain.ErrLastAdmin) {
		t.Fatalf("last admin: %v", err)
	}
}

func mustToken(t *testing.T, svc *authservice.Service, userID, refresh, facility string) string {
	t.Helper()
	pair, err := svc.SwitchFacilityAs(context.Background(), userID, refresh, facility, "")
	if err != nil {
		t.Fatal(err)
	}
	return pair.AccessToken
}

// TestSoloOwnerBackfillMigration applies the migrations up to 144, creates a solo facility the old way (admin only) and a clinic, then
// applies 145: the solo owner gains the doctor membership once, the clinic admin gains nothing; the down migration undoes it.
func TestSoloOwnerBackfillMigration(t *testing.T) {
	pool := testPool(t) // every migration applied; roll 145 back, seed the old shape, roll forward
	ctx := context.Background()
	down, err := os.ReadFile(filepath.Join("../../migrations", "000145_solo_owner_doctor_membership.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile(filepath.Join("../../migrations", "000145_solo_owner_doctor_membership.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down on a fresh database: %v", err)
	}
	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	user := func(e string) string {
		return one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $1) RETURNING id::text`, e)
	}
	fac := func(kind, createdBy string) string {
		f := one(`INSERT INTO facilities (name, kind, created_by) VALUES ('F', $1, $2) RETURNING id::text`, kind, createdBy)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'admin')`, createdBy, f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	so, co := user("so@x.test"), user("co@x.test")
	soloF, clinicF := fac("solo_doctor", so), fac("clinic", co)

	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up: %v", err)
	}
	roles := func(f string) string {
		rows, err := pool.Query(ctx, `SELECT role FROM memberships WHERE facility_id = $1`, f)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var r string
			_ = rows.Scan(&r)
			out = append(out, r)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	if got := roles(soloF); got != "admin,doctor" {
		t.Fatalf("solo after up: %s", got)
	}
	if got := roles(clinicF); got != "admin" {
		t.Fatalf("clinic after up: %s", got)
	}
	// Down returns to one role each and restores the unique index; up again is idempotent.
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if got := roles(soloF); got != "admin" {
		t.Fatalf("solo after down: %s", got)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := roles(soloF); got != "admin,doctor" {
		t.Fatalf("solo after second up: %s", got)
	}
}
