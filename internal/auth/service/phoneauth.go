package service

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/sms"
)

// Phone OTP rules (see docs/security-compliance.md). Counters live in Postgres (otp_codes), not Redis.
const (
	PhoneOTPTTL     = 5 * time.Minute
	RegistrationTTL = 15 * time.Minute
	phoneHourlyMax  = 5  // per phone and purpose
	ipHourlyMax     = 20 // per IP, all code purposes
	regPrefix       = "reg_"
)

// ipPurposes are the code purposes counted toward the per-IP hourly limit.
var ipPurposes = []string{
	domain.PurposePasswordReset, domain.PurposePhoneSignIn, domain.PurposePhoneReset, domain.PurposePhoneVerification,
}

// Phone OTP purposes as the API names them.
const (
	PhoneSignIn       = "sign_in"
	PhoneResetPwd     = "reset_password"
	PhoneVerifyNumber = "verify_phone"
)

// PhoneOTPSent is the answer to a code request. OTPID is the ID of the stored code row (also for unknown phones).
type PhoneOTPSent struct {
	OTPID       string
	ExpiresIn   int
	ResendAfter int
}

// PhoneVerifyKind says which result of VerifyPhoneOTP is set.
type PhoneVerifyKind string

// Results of VerifyPhoneOTP.
const (
	PhoneKindSignedIn     PhoneVerifyKind = "signed_in"
	PhoneKindChallenge    PhoneVerifyKind = "challenge"
	PhoneKindRegistration PhoneVerifyKind = "registration"
	PhoneKindReset        PhoneVerifyKind = "reset"
	PhoneKindVerified     PhoneVerifyKind = "verified"
)

// PhoneVerifyResult is what a correct phone code yields; fields depend on Kind.
type PhoneVerifyResult struct {
	Kind              PhoneVerifyKind
	Pair              *domain.TokenPair // signed_in
	Challenge         *Challenge        // challenge (the account has two-step verification)
	RegistrationToken string            // registration
	Phone             string            // registration: the canonical number
	ResetToken        string            // reset
	ExpiresIn         int               // seconds the registration or reset token is valid
}

// canonicalPhone turns Indonesian spellings (0812..., 62812..., +62812..., 812...) into +62812...; other international
// numbers keep their +. The message is non-empty when the number is unusable.
func canonicalPhone(in string) (phone, msg string) {
	in = strings.TrimSpace(in)
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, in)
	if n := len(digits); n < 9 || n > 15 {
		return "", "nomor telepon harus 9-15 digit"
	}
	switch {
	case strings.HasPrefix(in, "+"):
		return "+" + digits, ""
	case strings.HasPrefix(digits, "0"):
		return "+62" + digits[1:], ""
	case strings.HasPrefix(digits, "62"):
		return "+" + digits, ""
	default:
		return "+62" + digits, ""
	}
}

// phoneCandidates lists the spellings an account may have stored for a canonical number.
func phoneCandidates(canonical string) []string {
	if rest, ok := strings.CutPrefix(canonical, "+62"); ok {
		return []string{canonical, "62" + rest, "0" + rest, rest}
	}
	return []string{canonical, strings.TrimPrefix(canonical, "+")}
}

func phoneOTPPurpose(apiPurpose string) (string, bool) {
	switch apiPurpose {
	case PhoneSignIn:
		return domain.PurposePhoneSignIn, true
	case PhoneResetPwd:
		return domain.PurposePhoneReset, true
	case PhoneVerifyNumber:
		return domain.PurposePhoneVerification, true
	}
	return "", false
}

func (s *Service) phoneReady() error {
	if s.ph == nil || s.cfg.SMS == nil {
		return domain.ErrSMSUnavailable
	}
	return nil
}

// ipLimit rejects the request when this IP already asked for 20 codes in the last hour.
func (s *Service) ipLimit(ctx context.Context, now time.Time) error {
	if s.ph == nil {
		return nil
	}
	n, err := s.ph.CountOTPsByIPSince(ctx, ipPurposes, domain.ClientFrom(ctx).IP, now.Add(-time.Hour))
	if err != nil {
		return err
	}
	if n >= ipHourlyMax {
		return &domain.RateLimitError{Code: "rate_limited", RetryAfter: PhoneOTPTTL}
	}
	return nil
}

// RequestPhoneOTP sends a 6-digit SMS code. The answer is the same whether or not the phone is registered: for a phone
// that must not get a message (no verified account on a reset) the code row is stored but never sent, so limits and
// timing reveal nothing. userID is set only for verify_phone, which codes the profile's own number.
func (s *Service) RequestPhoneOTP(ctx context.Context, phone, apiPurpose, userID string) (PhoneOTPSent, error) {
	purpose, ok := phoneOTPPurpose(apiPurpose)
	if !ok {
		return PhoneOTPSent{}, &domain.ValidationError{Fields: map[string]string{"purpose": "tujuan tidak dikenal"}}
	}
	if err := s.phoneReady(); err != nil {
		return PhoneOTPSent{}, err
	}
	var holder domain.User
	switch purpose {
	case domain.PurposePhoneVerification:
		if userID == "" {
			return PhoneOTPSent{}, domain.ErrInvalidToken
		}
		u, err := s.store.UserByID(ctx, userID)
		if err != nil {
			return PhoneOTPSent{}, err
		}
		if u.Phone == "" {
			return PhoneOTPSent{}, domain.ErrPhoneMissing
		}
		if u.PhoneVerified {
			return PhoneOTPSent{}, domain.ErrPhoneAlreadyVerified
		}
		holder, phone = u, u.Phone
	}
	canonical, msg := canonicalPhone(phone)
	if msg != "" {
		return PhoneOTPSent{}, &domain.ValidationError{Fields: map[string]string{"phone": msg}}
	}

	now := s.now()
	if err := s.ipLimit(ctx, now); err != nil {
		return PhoneOTPSent{}, err
	}
	n, err := s.store.CountOTPsSince(ctx, purpose, canonical, now.Add(-time.Hour))
	if err != nil {
		return PhoneOTPSent{}, err
	}
	if n >= phoneHourlyMax {
		return PhoneOTPSent{}, &domain.RateLimitError{Code: "rate_limited", RetryAfter: PhoneOTPTTL}
	}
	if last, err := s.store.LastOTPAt(ctx, purpose, canonical); err != nil {
		return PhoneOTPSent{}, err
	} else if wait := ResendCooldown - now.Sub(last); wait > 0 {
		return PhoneOTPSent{}, &domain.RateLimitError{Code: "rate_limited", RetryAfter: wait}
	}

	// Who gets the code. sign_in goes to any number (an unknown one is the sign-up path); reset only to a verified phone.
	deliver, ownerID := true, ""
	switch purpose {
	case domain.PurposePhoneVerification:
		ownerID = holder.ID
	default:
		u, err := s.ph.UserByPhone(ctx, phoneCandidates(canonical))
		switch {
		case err == nil && u.PhoneVerified:
			ownerID = u.ID
		case err == nil || errors.Is(err, domain.ErrNotFound):
			deliver = purpose == domain.PurposePhoneSignIn
		default:
			return PhoneOTPSent{}, err
		}
	}
	code, row, err := s.createOTPRow(ctx, domain.OTP{UserID: ownerID, Purpose: purpose, Target: canonical}, PhoneOTPTTL)
	if err != nil {
		return PhoneOTPSent{}, err
	}
	if deliver {
		s.sendSMS(sms.Message{To: canonical, Body: fmt.Sprintf("Kode verifikasi Medikmu: %s. Berlaku 5 menit. Jangan bagikan kode ini kepada siapa pun.", code)})
	}
	return PhoneOTPSent{OTPID: row.ID, ExpiresIn: int(PhoneOTPTTL.Seconds()), ResendAfter: int(ResendCooldown.Seconds())}, nil
}

// sendSMS delivers in the background (inside the request when MailSync is set, for tests). Failures are logged
// without the number or the text.
func (s *Service) sendSMS(m sms.Message) {
	deliver := func(ctx context.Context) {
		if err := s.cfg.SMS.Send(ctx, m); err != nil {
			slog.Warn("send sms failed", "error", err)
		}
	}
	if s.cfg.MailSync {
		deliver(context.Background())
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		deliver(ctx)
	}()
}

// VerifyPhoneOTP checks a code by its otp_id. A wrong, expired, used or unknown code is ErrOTPInvalid; five wrong tries
// burn the code (ErrOTPAttemptsExceeded). userID (the bearer's account, "" when none) is needed only for verify_phone.
func (s *Service) VerifyPhoneOTP(ctx context.Context, otpID, code, userID string) (PhoneVerifyResult, error) {
	if err := s.phoneReady(); err != nil {
		return PhoneVerifyResult{}, err
	}
	if otpID == "" || len(otpID) > 64 { // the store compares as text, so a malformed id is just not found
		return PhoneVerifyResult{}, domain.ErrOTPInvalid
	}
	o, err := s.ph.OTPByID(ctx, otpID)
	if errors.Is(err, domain.ErrNotFound) {
		return PhoneVerifyResult{}, domain.ErrOTPInvalid
	}
	if err != nil {
		return PhoneVerifyResult{}, err
	}
	switch o.Purpose {
	case domain.PurposePhoneSignIn, domain.PurposePhoneReset:
	case domain.PurposePhoneVerification:
		if userID == "" {
			return PhoneVerifyResult{}, domain.ErrInvalidToken
		}
		if userID != o.UserID {
			return PhoneVerifyResult{}, domain.ErrOTPInvalid
		}
	default:
		return PhoneVerifyResult{}, domain.ErrOTPInvalid // not a phone code
	}
	now := s.now()
	if !now.Before(o.ExpiresAt) {
		if _, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
			return PhoneVerifyResult{}, err
		}
		return PhoneVerifyResult{}, domain.ErrOTPInvalid
	}
	if o.Attempts >= maxOTPAttempts {
		return PhoneVerifyResult{}, domain.ErrOTPAttemptsExceeded
	}
	if !hmac.Equal([]byte(o.CodeHash), []byte(s.otpHash(o.Purpose, o.Target, strings.TrimSpace(code)))) {
		n, err := s.store.AddOTPAttempt(ctx, o.ID)
		if err != nil {
			return PhoneVerifyResult{}, err
		}
		if o.UserID != "" {
			if u, err := s.store.UserByID(ctx, o.UserID); err == nil {
				s.event(ctx, u.ID, accountKey(u), domain.EventSignInFailed)
			}
		}
		if n >= maxOTPAttempts {
			if _, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
				return PhoneVerifyResult{}, err
			}
			return PhoneVerifyResult{}, domain.ErrOTPAttemptsExceeded
		}
		return PhoneVerifyResult{}, domain.ErrOTPInvalid
	}
	if won, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
		return PhoneVerifyResult{}, err
	} else if !won {
		return PhoneVerifyResult{}, domain.ErrOTPInvalid
	}

	switch o.Purpose {
	case domain.PurposePhoneReset:
		if o.UserID == "" {
			return PhoneVerifyResult{}, domain.ErrOTPInvalid
		}
		token, err := s.issueResetToken(ctx, o.UserID, now)
		if err != nil {
			return PhoneVerifyResult{}, err
		}
		return PhoneVerifyResult{Kind: PhoneKindReset, ResetToken: token, ExpiresIn: int(ResetTokenTTL.Seconds())}, nil

	case domain.PurposePhoneVerification:
		u, err := s.store.UserByID(ctx, o.UserID)
		if err != nil {
			return PhoneVerifyResult{}, err
		}
		if !s.holdsPhone(u, o.Target) {
			return PhoneVerifyResult{}, domain.ErrOTPInvalid // the profile phone changed since the code was sent
		}
		if err := s.ph.MarkPhoneVerified(ctx, u.ID, now); err != nil {
			return PhoneVerifyResult{}, err
		}
		return PhoneVerifyResult{Kind: PhoneKindVerified}, nil
	}

	// phone_sign_in: sign in the verified holder, or hand out a registration token.
	if o.UserID != "" {
		u, err := s.store.UserByID(ctx, o.UserID)
		if err == nil && u.PhoneVerified && s.holdsPhone(u, o.Target) {
			return s.signInByPhone(ctx, u)
		}
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return PhoneVerifyResult{}, err
		}
	}
	token, err := randomHex(32)
	if err != nil {
		return PhoneVerifyResult{}, err
	}
	token = regPrefix + token
	// The canonical phone rides in CodeHash: this row is a token, not a code, so it has no hash to keep.
	if _, err := s.store.CreateOTP(ctx, domain.OTP{
		Purpose: domain.PurposeRegistrationToken, Target: hashToken(token), CodeHash: o.Target,
		ExpiresAt: now.Add(RegistrationTTL),
	}, now); err != nil {
		return PhoneVerifyResult{}, err
	}
	return PhoneVerifyResult{Kind: PhoneKindRegistration, RegistrationToken: token, Phone: o.Target, ExpiresIn: int(RegistrationTTL.Seconds())}, nil
}

func (s *Service) holdsPhone(u domain.User, canonical string) bool {
	for _, c := range phoneCandidates(canonical) {
		if u.Phone == c {
			return true
		}
	}
	return false
}

// signInByPhone finishes a sign-in after a correct code. An account with two-step verification still gets its challenge,
// so a code from SMS is never a way around the second factor.
func (s *Service) signInByPhone(ctx context.Context, u domain.User) (PhoneVerifyResult, error) {
	if need, err := s.needsSecondStep(ctx, u.ID, ""); err != nil {
		return PhoneVerifyResult{}, err
	} else if need {
		ch, err := s.newChallenge(ctx, u.ID)
		if err != nil {
			return PhoneVerifyResult{}, err
		}
		return PhoneVerifyResult{Kind: PhoneKindChallenge, Challenge: ch}, nil
	}
	pair, err := s.completeSignIn(ctx, u, accountKey(u))
	if err != nil {
		return PhoneVerifyResult{}, err
	}
	return PhoneVerifyResult{Kind: PhoneKindSignedIn, Pair: &pair}, nil
}

// RegisterPhoneInput creates a patient account from a verified phone.
type RegisterPhoneInput struct {
	Token    string
	FullName string
	Email    string // optional, unverified
	Consent  bool
}

// RegisterPhone creates the account for the phone proven by VerifyPhoneOTP and signs it in. The token is single use. An
// account that claimed the number without verifying it loses the number.
func (s *Service) RegisterPhone(ctx context.Context, in RegisterPhoneInput) (domain.TokenPair, error) {
	if err := s.phoneReady(); err != nil {
		return domain.TokenPair{}, err
	}
	fields := map[string]string{}
	name := strings.TrimSpace(in.FullName)
	if name == "" || utf8.RuneCountInString(name) > 120 {
		fields["full_name"] = "nama wajib diisi (maksimal 120 karakter)"
	}
	if !in.Consent {
		fields["consent"] = "persetujuan syarat dan kebijakan privasi wajib"
	}
	email := normalizeEmail(in.Email)
	if email != "" {
		if a, err := mail.ParseAddress(email); err != nil || a.Address != email || strings.ContainsAny(email, " <>") {
			fields["email"] = "format email tidak valid"
		}
	}
	if len(fields) > 0 {
		return domain.TokenPair{}, &domain.ValidationError{Fields: fields}
	}
	if !strings.HasPrefix(in.Token, regPrefix) {
		return domain.TokenPair{}, domain.ErrRegistrationTokenInvalid
	}
	now := s.now()
	o, err := s.store.ActiveOTPByTarget(ctx, domain.PurposeRegistrationToken, hashToken(in.Token))
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !now.Before(o.ExpiresAt)) {
		return domain.TokenPair{}, domain.ErrRegistrationTokenInvalid
	}
	if err != nil {
		return domain.TokenPair{}, err
	}
	if email != "" { // checked before the token is spent, so a taken e-mail does not force a new code
		if _, err := s.store.UserByEmail(ctx, email); err == nil {
			return domain.TokenPair{}, domain.ErrEmailTaken
		} else if !errors.Is(err, domain.ErrNotFound) {
			return domain.TokenPair{}, err
		}
	}
	if won, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
		return domain.TokenPair{}, err
	} else if !won {
		return domain.TokenPair{}, domain.ErrRegistrationTokenInvalid
	}
	phone := o.CodeHash
	if _, err := s.ph.ReleasePhone(ctx, phoneCandidates(phone)); err != nil {
		return domain.TokenPair{}, err
	}
	user, err := s.ph.CreatePhoneUser(ctx, domain.User{Phone: phone, Email: email, FullName: name}, now)
	if err != nil {
		return domain.TokenPair{}, err
	}
	return s.completeSignIn(ctx, user, accountKey(user))
}

var localeRe = regexp.MustCompile(`^(id|en)$`)

// AccountUpdate is a change of the caller's profile. Phone "" clears it. AvatarSet says AvatarFileID applies ("" removes).
// Locale "" keeps the current one.
type AccountUpdate struct {
	FullName     string
	Phone        string
	AvatarSet    bool
	AvatarFileID string
	Locale       string
}

// UpdateAccount changes name, phone, avatar and language. Everything is validated before anything is written.
func (s *Service) UpdateAccount(ctx context.Context, userID string, in AccountUpdate) (domain.Me, error) {
	if in.Locale != "" && !localeRe.MatchString(in.Locale) {
		return domain.Me{}, &domain.ValidationError{Fields: map[string]string{"locale": "bahasa harus id atau en"}}
	}
	if in.AvatarSet && in.AvatarFileID != "" {
		if !uuidRe.MatchString(in.AvatarFileID) {
			return domain.Me{}, &domain.ValidationError{Fields: map[string]string{"avatar_file_id": "id berkas tidak valid"}}
		}
		if s.cfg.Avatars == nil {
			return domain.Me{}, domain.ErrFileNotFound
		}
		if err := s.cfg.Avatars.Attach(ctx, userID, in.AvatarFileID); err != nil {
			return domain.Me{}, err
		}
	}
	if _, err := s.UpdateProfile(ctx, userID, in.FullName, in.Phone); err != nil {
		return domain.Me{}, err
	}
	if s.ph != nil {
		if in.AvatarSet {
			if err := s.ph.SetAvatar(ctx, userID, in.AvatarFileID); err != nil {
				return domain.Me{}, err
			}
		}
		if in.Locale != "" {
			if err := s.ph.SetLocale(ctx, userID, in.Locale); err != nil {
				return domain.Me{}, err
			}
		}
	}
	return s.Me(ctx, userID)
}
