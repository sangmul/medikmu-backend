package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var pinRe = regexp.MustCompile(`^[0-9]{4,6}$`)

// argon2id parameters of the PIN hash (a PIN is short, so the cost is in the hash and in the lockout).
const (
	pinTime    = 1
	pinMemory  = 64 * 1024
	pinThreads = 4
	pinKeyLen  = 32
)

func hashPin(pin string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("pin salt: %w", err)
	}
	key := argon2.IDKey([]byte(pin), salt, pinTime, pinMemory, pinThreads, pinKeyLen)
	return fmt.Sprintf("argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, pinMemory, pinTime, pinThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

func verifyPinHash(encoded, pin string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "argon2id" {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[3])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[4])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	keyLen := uint32(min(len(want), 1<<16)) // #nosec G115 -- bounded above
	got := argon2.IDKey([]byte(pin), salt, t, m, p, keyLen)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// checkPin verifies the caller's PIN with the lockout: 5 wrong tries lock it for 15 minutes. The PIN is never logged or put in an error.
func (s *Service) checkPin(ctx context.Context, who authctx.Principal, pin string) error {
	hash, until, found, err := s.store.PinHash(ctx, who.FacilityID, who.UserID)
	if err != nil {
		return err
	}
	if !found {
		return domain.ErrPinNotSet
	}
	now := s.now()
	if until != nil && until.After(now) {
		return &domain.PinLockedError{RetryAfter: until.Sub(now)}
	}
	if verifyPinHash(hash, pin) {
		return s.store.PinOK(ctx, who.FacilityID, who.UserID)
	}
	left, err := s.store.PinFailed(ctx, who.FacilityID, who.UserID, now.Add(domain.PinLockFor))
	if err != nil {
		return err
	}
	if left == 0 {
		return &domain.PinLockedError{RetryAfter: domain.PinLockFor}
	}
	return &domain.PinInvalidError{TriesLeft: left}
}

// SetPin sets or changes the pharmacist's PIN (pharmacist only). An existing PIN must be confirmed with `current`.
func (s *Service) SetPin(ctx context.Context, who authctx.Principal, pin, current string) error {
	if err := s.access(ctx, who, PH); err != nil {
		return err
	}
	if !pinRe.MatchString(pin) {
		return &domain.ValidationError{Fields: map[string]string{"pin": "4 sampai 6 angka"}}
	}
	if _, _, found, err := s.store.PinHash(ctx, who.FacilityID, who.UserID); err != nil {
		return err
	} else if found {
		if err := s.checkPin(ctx, who, current); err != nil {
			return err
		}
	}
	hash, err := hashPin(pin)
	if err != nil {
		return err
	}
	if err := s.store.SetPin(ctx, who.FacilityID, who.UserID, hash); err != nil {
		return err
	}
	return s.rec(ctx, who, "pharmacy.pin.set", "pharmacist_pin", who.UserID, nil)
}
