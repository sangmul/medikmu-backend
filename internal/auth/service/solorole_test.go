package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

// A solo owner holds admin and doctor in one facility (ADR 0010); the session acts as one of them.
func TestSwitchFacilityAs_SoloOwnerPicksRole(t *testing.T) {
	svc, st := newSvc(t)
	pair := register(t, svc, "solo@example.com")
	p, _ := svc.VerifyAccessToken(pair.AccessToken)
	st.AddMembership(p.UserID, "solo-1", domain.RoleAdmin)
	st.AddMembership(p.UserID, "solo-1", domain.RoleDoctor)
	st.AddMembership(p.UserID, "clinic-1", domain.RoleNurse)
	ctx := context.Background()

	// Rejected switches first: none of them consumes the refresh token.
	rejected := []struct {
		name, facility, role string
		validation           bool
	}{
		{"role not held here", "solo-1", domain.RoleNurse, false},
		{"doctor is not held in the clinic", "clinic-1", domain.RoleDoctor, false},
		{"role without facility", "", domain.RoleDoctor, true},
	}
	for _, tc := range rejected {
		_, err := svc.SwitchFacilityAs(ctx, p.UserID, pair.RefreshToken, tc.facility, tc.role)
		var ve *domain.ValidationError
		if tc.validation && !errors.As(err, &ve) {
			t.Fatalf("%s: want validation error, got %v", tc.name, err)
		}
		if !tc.validation && !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("%s: want ErrForbidden, got %v", tc.name, err)
		}
	}

	accepted := []struct{ name, facility, role, wantRole string }{
		{"default is admin", "solo-1", "", domain.RoleAdmin},
		{"doctor", "solo-1", domain.RoleDoctor, domain.RoleDoctor},
		{"admin explicit", "solo-1", domain.RoleAdmin, domain.RoleAdmin},
		{"single role needs no choice", "clinic-1", "", domain.RoleNurse},
	}
	cur := pair
	for _, tc := range accepted {
		got, err := svc.SwitchFacilityAs(ctx, p.UserID, cur.RefreshToken, tc.facility, tc.role)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		pr, _ := svc.VerifyAccessToken(got.AccessToken)
		if pr.FacilityID != tc.facility || pr.Role != tc.wantRole {
			t.Fatalf("%s: want %s/%s, got %+v", tc.name, tc.facility, tc.wantRole, pr)
		}
		cur = got
	}
}

func TestRefreshKeepsChosenRole(t *testing.T) {
	svc, st := newSvc(t)
	pair := register(t, svc, "solo2@example.com")
	p, _ := svc.VerifyAccessToken(pair.AccessToken)
	st.AddMembership(p.UserID, "solo-1", domain.RoleAdmin)
	st.AddMembership(p.UserID, "solo-1", domain.RoleDoctor)
	ctx := context.Background()

	doc, err := svc.SwitchFacilityAs(ctx, p.UserID, pair.RefreshToken, "solo-1", domain.RoleDoctor)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		doc, err = svc.Refresh(ctx, doc.RefreshToken)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := svc.VerifyAccessToken(doc.AccessToken); got.Role != domain.RoleDoctor {
			t.Fatalf("refresh %d changed the role to %q", i, got.Role)
		}
	}
	// Switching back to admin sticks too.
	adm, err := svc.SwitchFacilityAs(ctx, p.UserID, doc.RefreshToken, "solo-1", domain.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	adm, _ = svc.Refresh(ctx, adm.RefreshToken)
	if got, _ := svc.VerifyAccessToken(adm.AccessToken); got.Role != domain.RoleAdmin {
		t.Fatalf("want admin, got %q", got.Role)
	}
}

func TestRefreshFallsBackWhenChosenRoleIsGone(t *testing.T) {
	svc, st := newSvc(t)
	pair := register(t, svc, "solo3@example.com")
	p, _ := svc.VerifyAccessToken(pair.AccessToken)
	st.AddMembership(p.UserID, "solo-1", domain.RoleAdmin)
	st.AddMembership(p.UserID, "solo-1", domain.RoleDoctor)
	ctx := context.Background()
	doc, err := svc.SwitchFacilityAs(ctx, p.UserID, pair.RefreshToken, "solo-1", domain.RoleDoctor)
	if err != nil {
		t.Fatal(err)
	}
	st.RemoveMembership(p.UserID, "solo-1")
	st.AddMembership(p.UserID, "solo-1", domain.RoleAdmin)
	next, err := svc.Refresh(ctx, doc.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.VerifyAccessToken(next.AccessToken); got.Role != domain.RoleAdmin {
		t.Fatalf("want fallback to admin, got %q", got.Role)
	}
}

func TestMeShowsBothMembershipsAndActiveRole(t *testing.T) {
	svc, st := newSvc(t)
	pair := register(t, svc, "solo4@example.com")
	p, _ := svc.VerifyAccessToken(pair.AccessToken)
	st.AddMembership(p.UserID, "solo-1", domain.RoleAdmin)
	st.AddMembership(p.UserID, "solo-1", domain.RoleDoctor)
	me, err := svc.Me(context.Background(), p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if len(me.Memberships) != 2 {
		t.Fatalf("want 2 memberships, got %d", len(me.Memberships))
	}
}

func TestLoginWithTwoRolesInOneFacilityPicksIt(t *testing.T) {
	svc, st := newSvc(t)
	pair := register(t, svc, "solo5@example.com")
	p, _ := svc.VerifyAccessToken(pair.AccessToken)
	st.AddMembership(p.UserID, "solo-1", domain.RoleAdmin)
	st.AddMembership(p.UserID, "solo-1", domain.RoleDoctor)
	login, err := svc.Login(context.Background(), "solo5@example.com", "correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.VerifyAccessToken(login.AccessToken); got.FacilityID != "solo-1" || got.Role != domain.RoleAdmin {
		t.Fatalf("want solo-1/admin, got %+v", got)
	}
}
