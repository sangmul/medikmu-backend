package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 authenticator apps use HMAC-SHA1
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	totpPeriod = 30 // seconds
	totpDigits = 6
	totpIssuer = "Medikmu"
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret returns a random 160-bit secret.
func newTOTPSecret() ([]byte, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("generate totp secret: %w", err)
	}
	return b, nil
}

// totpCode is the RFC 6238 code of a secret for a time step (RFC 4226 dynamic truncation).
func totpCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step)) //nolint:gosec // step is a positive Unix time / 30
	m := hmac.New(sha1.New, secret)                  //nolint:gosec // see import
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, bin%1_000_000)
}

// matchTOTP checks a code against the steps around now (+-1, for clock drift) and returns the step it matched.
func matchTOTP(secret []byte, code string, nowUnix int64) (int64, bool) {
	cur := nowUnix / totpPeriod
	found, step := 0, int64(0)
	for d := int64(-1); d <= 1; d++ { // all three are compared, so timing does not show which one matched
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, cur+d)), []byte(code)) == 1 {
			found, step = 1, cur+d
		}
	}
	return step, found == 1
}

func otpauthURI(email string, secret []byte) string {
	label := url.PathEscape(totpIssuer) + ":" + strings.ReplaceAll(url.PathEscape(email), "@", "%40")
	return fmt.Sprintf("otpauth://totp/%s?secret=%s&issuer=%s&digits=%d&period=%d", label, b32.EncodeToString(secret), totpIssuer, totpDigits, totpPeriod)
}

// sealSecret encrypts a TOTP secret with AES-256-GCM; the user id is bound as additional data so a stolen ciphertext
// cannot be moved to another account.
func sealSecret(key, secret []byte, userID string) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("totp nonce: %w", err)
	}
	return gcm.Seal(nonce, nonce, secret, []byte(userID)), nil
}

func openSecret(key, sealed []byte, userID string) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize() {
		return nil, errors.New("totp secret is corrupt")
	}
	out, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte(userID))
	if err != nil {
		return nil, fmt.Errorf("decrypt totp secret: %w", err)
	}
	return out, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("totp key: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("totp cipher: %w", err)
	}
	return gcm, nil
}

const backupAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no I, O, 0, 1

// newBackupCode returns a code formatted XXXX-XXXX.
func newBackupCode() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate backup code: %w", err)
	}
	out := make([]byte, 0, 9)
	for i, x := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, backupAlphabet[int(x)%len(backupAlphabet)]) // 256 % 32 == 0: no modulo bias
	}
	return string(out), nil
}

// normalizeBackupCode upper-cases a code and drops dashes and spaces. ok is false when it cannot be a backup code.
func normalizeBackupCode(s string) (string, bool) {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(s))
	if len(s) != 8 {
		return "", false
	}
	for _, r := range s {
		if !strings.ContainsRune(backupAlphabet, r) {
			return "", false
		}
	}
	return s, true
}

func isSixDigits(s string) bool {
	if len(s) != totpDigits {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
