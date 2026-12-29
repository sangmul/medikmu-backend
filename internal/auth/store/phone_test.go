package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

func TestPhoneUsers(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// A phone-only account: no e-mail, no password, verified phone, consent recorded.
	u, err := st.CreatePhoneUser(ctx, domain.User{Phone: "+6281233445566", FullName: "Siti"}, now)
	if err != nil || u.ID == "" || !u.PhoneVerified || u.Locale != "id" {
		t.Fatalf("create: %v %+v", err, u)
	}
	var consent *time.Time
	if err := pool.QueryRow(ctx, `SELECT consent_at FROM users WHERE id = $1`, u.ID).Scan(&consent); err != nil || consent == nil || !consent.Equal(now) {
		t.Fatalf("consent_at: %v %v", consent, err)
	}
	got, err := st.UserByID(ctx, u.ID)
	if err != nil || got.Email != "" || got.PasswordHash != "" || got.Phone != "+6281233445566" || !got.PhoneVerified {
		t.Fatalf("read back: %v %+v", err, got)
	}
	// Two phone-only accounts must not collide on the missing e-mail.
	if _, err := st.CreatePhoneUser(ctx, domain.User{Phone: "+6281200000001", FullName: "B"}, now); err != nil {
		t.Fatalf("second phone-only user: %v", err)
	}
	if _, err := st.CreatePhoneUser(ctx, domain.User{Phone: "+6281233445566", FullName: "Dup"}, now); !errors.Is(err, domain.ErrPhoneTaken) {
		t.Fatalf("dup phone: %v", err)
	}
	if _, err := st.CreateUser(ctx, domain.User{Email: "e@example.com", PasswordHash: "h", FullName: "E"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePhoneUser(ctx, domain.User{Phone: "+6281200000002", Email: "e@example.com", FullName: "E2"}, now); !errors.Is(err, domain.ErrEmailTaken) {
		t.Fatalf("dup email: %v", err)
	}
	// An e-mail lookup of "" must not match a phone-only account.
	if _, err := st.UserByEmail(ctx, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("empty email lookup: %v", err)
	}

	// UserByPhone matches any stored spelling, preferring a verified holder.
	for _, cands := range [][]string{{"+6281233445566"}, {"x", "+6281233445566", "6281233445566"}} {
		if f, err := st.UserByPhone(ctx, cands); err != nil || f.ID != u.ID {
			t.Fatalf("by phone %v: %v %+v", cands, err, f)
		}
	}
	if _, err := st.UserByPhone(ctx, []string{"+6281299999999"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown phone: %v", err)
	}

	// ReleasePhone frees an unverified claim and leaves a verified one alone.
	claimer, _ := st.CreateUser(ctx, domain.User{Email: "c@example.com", Phone: "081277778888", PasswordHash: "h", FullName: "C"})
	if released, err := st.ReleasePhone(ctx, []string{"+6281277778888", "081277778888"}); err != nil || !released {
		t.Fatalf("release: %v %v", released, err)
	}
	if c, _ := st.UserByID(ctx, claimer.ID); c.Phone != "" {
		t.Fatalf("claim kept: %q", c.Phone)
	}
	if released, err := st.ReleasePhone(ctx, []string{"+6281233445566"}); err != nil || released {
		t.Fatalf("verified phone released: %v %v", released, err)
	}

	// MarkPhoneVerified needs a phone.
	if err := st.MarkPhoneVerified(ctx, claimer.ID, now); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("verify without phone: %v", err)
	}
	if _, err := st.UpdateProfile(ctx, claimer.ID, "C", "081277778888"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkPhoneVerified(ctx, claimer.ID, now); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.UserByID(ctx, claimer.ID); !c.PhoneVerified {
		t.Fatal("not verified")
	}
}

func TestPhoneOTPRows(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	o, err := st.CreateOTP(ctx, domain.OTP{Purpose: domain.PurposePhoneSignIn, Target: "+6281233445566", CodeHash: "h", ExpiresAt: now.Add(5 * time.Minute), IP: "203.0.113.5"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.OTPByID(ctx, o.ID); err != nil || got.ID != o.ID || got.Purpose != domain.PurposePhoneSignIn {
		t.Fatalf("by id: %v %+v", err, got)
	}
	// Malformed ids are simply not found, not an SQL error.
	for _, id := range []string{"", "nope", "00000000-0000-4000-8000-000000000000"} {
		if _, err := st.OTPByID(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
	// New phone purposes pass the CHECK constraint.
	for _, p := range []string{domain.PurposePhoneReset, domain.PurposePhoneVerification, domain.PurposeRegistrationToken} {
		if _, err := st.CreateOTP(ctx, domain.OTP{Purpose: p, Target: "t-" + p, CodeHash: "h", ExpiresAt: now.Add(time.Minute)}, now); err != nil {
			t.Fatalf("purpose %s: %v", p, err)
		}
	}

	purposes := []string{domain.PurposePhoneSignIn, domain.PurposePhoneReset}
	if n, err := st.CountOTPsByIPSince(ctx, purposes, "203.0.113.5", now.Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("count by ip: %d %v", n, err)
	}
	if n, _ := st.CountOTPsByIPSince(ctx, purposes, "203.0.113.6", now.Add(-time.Hour)); n != 0 {
		t.Fatalf("other ip: %d", n)
	}
	if n, _ := st.CountOTPsByIPSince(ctx, []string{domain.PurposePasswordReset}, "203.0.113.5", now.Add(-time.Hour)); n != 0 {
		t.Fatalf("other purpose: %d", n)
	}
	if n, _ := st.CountOTPsByIPSince(ctx, purposes, "203.0.113.5", now.Add(time.Minute)); n != 0 {
		t.Fatalf("window: %d", n)
	}
	if n, err := st.CountOTPsByIPSince(ctx, purposes, "", now.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("empty ip is never limited: %d %v", n, err)
	}

	// A consumed code is gone for OTPByID.
	if ok, err := st.ConsumeOTP(ctx, o.ID, now); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := st.OTPByID(ctx, o.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("consumed: %v", err)
	}
}

func TestAvatarAndLocale(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u, _ := st.CreateUser(ctx, domain.User{Email: "av@example.com", PasswordHash: "h", FullName: "Av"})

	var fileID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO files (owner_user_id, purpose, storage_key, file_name, content_type, size_bytes, sha256, status)
		VALUES ($1, 'avatar', 'k1', 'a.png', 'image/png', 10, 'x', 'ready') RETURNING id`, u.ID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAvatar(ctx, u.ID, fileID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLocale(ctx, u.ID, "en"); err != nil {
		t.Fatal(err)
	}
	got, _ := st.UserByID(ctx, u.ID)
	if got.AvatarFileID != fileID || got.Locale != "en" {
		t.Fatalf("user: %+v", got)
	}
	if err := st.SetLocale(ctx, u.ID, "fr"); err == nil {
		t.Fatal("locale CHECK did not reject fr")
	}
	if err := st.SetAvatar(ctx, u.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UserByID(ctx, u.ID); got.AvatarFileID != "" {
		t.Fatalf("avatar not cleared: %q", got.AvatarFileID)
	}
	// Deleting the file clears the avatar reference instead of failing.
	_ = st.SetAvatar(ctx, u.ID, fileID)
	if _, err := pool.Exec(ctx, `DELETE FROM files WHERE id = $1`, fileID); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UserByID(ctx, u.ID); got.AvatarFileID != "" {
		t.Fatalf("dangling avatar: %q", got.AvatarFileID)
	}
}
