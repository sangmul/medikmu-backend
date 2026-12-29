// Package gateway holds payment gateway adapters. Fake is for development and tests: it makes up VA numbers and QR payloads and
// verifies callbacks with an HMAC-SHA256 of the body in the X-Signature header, the shape a real adapter would also reduce to.
package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/subscription/domain"
)

// SignatureHeader carries the hex HMAC of the request body.
const SignatureHeader = "X-Signature"

// Fake is a gateway that talks to nobody.
type Fake struct{ secret []byte }

var _ domain.Gateway = (*Fake)(nil)

// NewFake returns a fake gateway. An empty secret makes every callback fail verification (unsigned callbacks are never accepted).
func NewFake(webhookSecret string) *Fake { return &Fake{secret: []byte(webhookSecret)} }

// Name is the provider segment of the webhook path.
func (*Fake) Name() string { return "fake" }

func digits(n int) (string, error) {
	var b strings.Builder
	for range n {
		d, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", fmt.Errorf("random digit: %w", err)
		}
		b.WriteString(d.String())
	}
	return b.String(), nil
}

// CreateVA makes a BCA-style virtual account number.
func (*Fake) CreateVA(_ context.Context, paymentID string, _ int64, _ time.Time) (string, string, error) {
	d, err := digits(12)
	if err != nil {
		return "", "", err
	}
	return "39358" + d, "fake-va-" + paymentID, nil
}

// CreateQRIS makes an EMV-looking payload.
func (*Fake) CreateQRIS(_ context.Context, paymentID string, amount int64, _ time.Time) (string, string, error) {
	d, err := digits(8)
	if err != nil {
		return "", "", err
	}
	return "00020101021226" + strconv.FormatInt(amount, 10) + d + "6304ABCD", "fake-qr-" + paymentID, nil
}

// Sign returns the signature a callback body must carry (for tests and the dev simulator).
func (f *Fake) Sign(body []byte) string {
	m := hmac.New(sha256.New, f.secret)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// VerifyWebhook checks the signature and maps the callback.
func (f *Fake) VerifyWebhook(header map[string]string, body []byte) (domain.Settlement, error) {
	if len(f.secret) == 0 {
		return domain.Settlement{}, domain.ErrInvalidSignature
	}
	got, err := hex.DecodeString(header[SignatureHeader])
	m := hmac.New(sha256.New, f.secret)
	m.Write(body)
	if err != nil || !hmac.Equal(got, m.Sum(nil)) {
		return domain.Settlement{}, domain.ErrInvalidSignature
	}
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		return domain.Settlement{}, fmt.Errorf("webhook body: %w", err)
	}
	str := func(k string) string { s, _ := in[k].(string); return s }
	st := domain.Settlement{PaymentID: str("order_id"), TxID: str("transaction_id")}
	if n, err := strconv.ParseInt(strings.TrimSuffix(str("gross_amount"), ".00"), 10, 64); err == nil {
		st.Amount = n
	}
	switch str("transaction_status") {
	case "settlement", "capture":
		st.Status = domain.WebhookSettled
	case "expire":
		st.Status = domain.WebhookExpired
	case "deny", "cancel", "failure":
		st.Status = domain.WebhookFailed
	default:
		st.Status = domain.WebhookIgnored
	}
	delete(in, "signature_key")
	st.Raw = in
	return st, nil
}
