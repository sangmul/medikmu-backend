package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
	"github.com/sangmul/medikmu-backend/internal/facilities/facilitiestest"
	"github.com/sangmul/medikmu-backend/internal/facilities/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
)

func newMailEnv() (*env, *mailer.Memory, *time.Time) {
	st, au, mm := facilitiestest.NewMemStore(), &audit.Memory{}, &mailer.Memory{}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	svc := service.New(st, au, service.WithMailer(mm, "https://app.medikmu.test/"), service.WithClock(func() time.Time { return now }))
	return &env{svc: svc, store: st, audit: au}, mm, &now
}

func TestInviteIsEmailedWithJoinLink(t *testing.T) {
	e, mm, _ := newMailEnv()
	admin, _ := e.setup(t)
	res, err := e.svc.Invite(context.Background(), admin, "perawat@mail.com", domain.RoleNurse)
	if err != nil || !res.EmailSent {
		t.Fatalf("invite: %v %+v", err, res)
	}
	msgs := mm.Messages()
	if len(msgs) != 1 || msgs[0].To != "perawat@mail.com" || !strings.Contains(msgs[0].Body, "https://app.medikmu.test/join?token="+res.Token) {
		t.Fatalf("mail: %+v", msgs)
	}
}

func TestInviteMailFailureDoesNotFailTheInvite(t *testing.T) {
	e, mm, _ := newMailEnv()
	mm.Err = errors.New("smtp down")
	admin, _ := e.setup(t)
	res, err := e.svc.Invite(context.Background(), admin, "perawat@mail.com", domain.RoleNurse)
	if err != nil || res.EmailSent || res.Token == "" {
		t.Fatalf("want a created invite with email_sent=false: %v %+v", err, res)
	}
}

func TestResendRotatesTokenAndOldOneStopsWorking(t *testing.T) {
	e, mm, now := newMailEnv()
	admin, fid := e.setup(t)
	ctx := context.Background()
	first, _ := e.svc.Invite(ctx, admin, "dokter@mail.com", domain.RoleDoctor)

	*now = now.Add(3 * 24 * time.Hour)
	second, err := e.svc.ResendInvite(ctx, admin, first.Invite.ID)
	if err != nil || !second.EmailSent || second.Token == first.Token || second.Invite.ID != first.Invite.ID {
		t.Fatalf("resend: %v %+v", err, second)
	}
	if !second.Invite.ExpiresAt.Equal(now.Add(service.InviteTTL)) {
		t.Fatalf("expiry must reset to 7 days from now: %v", second.Invite.ExpiresAt)
	}
	if len(mm.Messages()) != 2 {
		t.Fatalf("resend must e-mail again")
	}

	doc := e.store.AddUser("Dr. Budi", "dokter@mail.com")
	if _, err := e.svc.AcceptInvite(ctx, personal(doc), first.Token, nil); !errors.Is(err, domain.ErrInviteInvalid) {
		t.Fatalf("old token must be rejected: %v", err)
	}
	if _, err := e.svc.AcceptInvite(ctx, personal(doc), second.Token, nil); err != nil {
		t.Fatalf("new token: %v", err)
	}
	if e.store.Role(fid, doc) != domain.RoleDoctor {
		t.Fatal("membership missing")
	}
	// accepted invites cannot be re-sent
	if _, err := e.svc.ResendInvite(ctx, admin, first.Invite.ID); !errors.Is(err, domain.ErrInviteNotPending) {
		t.Fatalf("accepted: %v", err)
	}
}

func TestResendRulesAndLimit(t *testing.T) {
	e, _, now := newMailEnv()
	admin, _ := e.setup(t)
	ctx := context.Background()
	inv, _ := e.svc.Invite(ctx, admin, "dokter@mail.com", domain.RoleDoctor)

	if _, err := e.svc.ResendInvite(ctx, inFacility(admin.UserID, admin.FacilityID, domain.RoleDoctor), inv.Invite.ID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("non-admin: %v", err)
	}
	if _, err := e.svc.ResendInvite(ctx, admin, "not-a-uuid"); !errors.Is(err, domain.ErrInviteNotFound) {
		t.Errorf("bad id: %v", err)
	}
	if _, err := e.svc.ResendInvite(ctx, admin, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, domain.ErrInviteNotFound) {
		t.Errorf("unknown: %v", err)
	}
	// another facility's admin cannot resend it
	otherOwner := e.store.AddUser("Other", "other@example.com")
	of, _ := e.svc.CreateFacility(ctx, personal(otherOwner), clinic())
	if _, err := e.svc.ResendInvite(ctx, inFacility(otherOwner, of.ID, domain.RoleAdmin), inv.Invite.ID); !errors.Is(err, domain.ErrInviteNotFound) {
		t.Errorf("cross-facility: %v", err)
	}

	for i := range 3 {
		if _, err := e.svc.ResendInvite(ctx, admin, inv.Invite.ID); err != nil {
			t.Fatalf("resend %d: %v", i+1, err)
		}
	}
	if _, err := e.svc.ResendInvite(ctx, admin, inv.Invite.ID); !errors.Is(err, domain.ErrResendLimit) {
		t.Fatalf("4th resend: %v", err)
	}
	*now = now.Add(25 * time.Hour)
	if _, err := e.svc.ResendInvite(ctx, admin, inv.Invite.ID); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}
