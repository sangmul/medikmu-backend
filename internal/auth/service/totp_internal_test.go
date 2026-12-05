package service

import (
	"bytes"
	"strings"
	"testing"
)

// RFC 6238 appendix B (SHA-1, secret "12345678901234567890"); the 6-digit code is the last 6 digits of the 8-digit one.
func TestTOTPCode_RFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for _, v := range []struct {
		unix int64
		want string
	}{{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"}, {1234567890, "005924"}, {2000000000, "279037"}} {
		if got := totpCode(secret, v.unix/30); got != v.want {
			t.Errorf("t=%d: got %s want %s", v.unix, got, v.want)
		}
	}
}

func TestMatchTOTP_WindowAndStep(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := int64(1_700_000_010)
	cur := now / 30
	for d, ok := range map[int64]bool{-2: false, -1: true, 0: true, 1: true, 2: false} {
		step, got := matchTOTP(secret, totpCode(secret, cur+d), now)
		if got != ok || (ok && step != cur+d) {
			t.Errorf("offset %d: got %v step %d", d, got, step)
		}
	}
	if _, ok := matchTOTP(secret, "000000x", now); ok {
		t.Error("garbage accepted")
	}
}

func TestSealSecret(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	secret := []byte("super secret value!!")
	sealed, err := sealSecret(key, secret, "user-1")
	if err != nil || bytes.Contains(sealed, secret) {
		t.Fatalf("seal: %v", err)
	}
	if got, err := openSecret(key, sealed, "user-1"); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open: %v %q", err, got)
	}
	if _, err := openSecret(key, sealed, "user-2"); err == nil {
		t.Error("ciphertext opened for another user")
	}
	if _, err := openSecret(bytes.Repeat([]byte{8}, 32), sealed, "user-1"); err == nil {
		t.Error("ciphertext opened with another key")
	}
	if _, err := openSecret(key, sealed[:5], "user-1"); err == nil {
		t.Error("truncated ciphertext accepted")
	}
}

func TestBackupCodes(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		c, err := newBackupCode()
		if err != nil || len(c) != 9 || c[4] != '-' || seen[c] {
			t.Fatalf("code %q: %v", c, err)
		}
		seen[c] = true
		if n, ok := normalizeBackupCode(strings.ToLower(c)); !ok || len(n) != 8 {
			t.Fatalf("normalize %q", c)
		}
	}
	for _, bad := range []string{"", "1234", "ABCD-EFGH-J", "ABCD-EFG0", "ABCD-EFGI"} {
		if _, ok := normalizeBackupCode(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}
