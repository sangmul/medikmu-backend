// Package bpjs is the production client of the BPJS Kesehatan VClaim web service, used to check whether a participant's card is
// active. It speaks the documented protocol: each request carries X-cons-id, X-timestamp, X-signature (base64 of HMAC-SHA256 over
// "consId&timestamp" with the secret key) and user_key; each answer's `response` is AES-256-CBC encrypted with a key derived
// from consId, secret and timestamp, then LZString compressed. The module that uses it holds only a one-method port, so a fake
// replaces it in tests. The card number is never logged and never appears in an error.
package bpjs

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is the partnership credentials. All four are required.
type Config struct {
	BaseURL   string // e.g. https://apijkn.bpjs-kesehatan.go.id/vclaim-rest (no trailing slash)
	ConsID    string
	SecretKey string
	UserKey   string
}

// Valid reports whether every credential is set.
func (c Config) Valid() bool {
	return c.BaseURL != "" && c.ConsID != "" && c.SecretKey != "" && c.UserKey != ""
}

// Result is the answer for one card.
type Result struct {
	Found  bool   // false: BPJS does not know the number
	Active bool   // the participant's status is active
	Text   string // the status in words, e.g. "Aktif"
}

// ErrUnavailable covers every failure to get an answer: network, signature, a BPJS outage, a malformed body.
var ErrUnavailable = errors.New("bpjs: service unavailable")

var cardRe = regexp.MustCompile(`^\d{13}$`)

// Client calls VClaim.
type Client struct {
	cfg  Config
	http *http.Client
	now  func() time.Time
}

// Option customises a Client.
type Option func(*Client)

// WithHTTPClient replaces the HTTP client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithClock replaces the clock (tests).
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// New returns a client. The HTTP client has an 8 second timeout.
func New(cfg Config, opts ...Option) (*Client, error) {
	if !cfg.Valid() {
		return nil, errors.New("bpjs: BPJS_VCLAIM_URL, BPJS_CONS_ID, BPJS_SECRET_KEY and BPJS_USER_KEY must all be set")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("bpjs: BPJS_VCLAIM_URL must be an http(s) URL")
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	c := &Client{cfg: cfg, http: &http.Client{Timeout: 8 * time.Second}, now: time.Now}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Sign returns the timestamp and signature of a request made now.
func (c *Client) sign() (stamp, signature string) {
	stamp = strconv.FormatInt(c.now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(c.cfg.SecretKey))
	mac.Write([]byte(c.cfg.ConsID + "&" + stamp))
	return stamp, base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

type envelope struct {
	MetaData struct {
		Code    json.Number `json:"code"`
		Message string      `json:"message"`
	} `json:"metaData"`
	Response json.RawMessage `json:"response"`
}

type participant struct {
	Peserta struct {
		Status struct {
			Code string `json:"kode"`
			Text string `json:"keterangan"`
		} `json:"statusPeserta"`
	} `json:"peserta"`
}

// Check asks whether the card is active on today's date (Asia/Jakarta). A number BPJS does not know is Found: false, not an error.
func (c *Client) Check(ctx context.Context, number string) (Result, error) {
	if !cardRe.MatchString(number) {
		return Result{Found: false, Text: "Nomor kartu tidak valid"}, nil
	}
	stamp, sig := c.sign()
	day := c.now().In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+"/Peserta/nokartu/"+number+"/tglSEP/"+day, nil)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	req.Header.Set("X-cons-id", c.cfg.ConsID)
	req.Header.Set("X-timestamp", stamp)
	req.Header.Set("X-signature", sig)
	req.Header.Set("user_key", c.cfg.UserKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// The URL holds the card number: never wrap the transport error, which prints it.
		return Result{}, ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		return Result{}, ErrUnavailable
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Result{}, ErrUnavailable
	}
	switch env.MetaData.Code.String() {
	case "200":
	case "201", "204": // no such participant
		return Result{Found: false, Text: "Tidak ditemukan"}, nil
	default:
		return Result{}, fmt.Errorf("%w: code %s", ErrUnavailable, env.MetaData.Code.String())
	}
	var enc string
	if err := json.Unmarshal(env.Response, &enc); err != nil {
		return Result{}, ErrUnavailable
	}
	plain, err := c.decrypt(enc, stamp)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	var p participant
	if err := json.Unmarshal([]byte(plain), &p); err != nil || p.Peserta.Status.Code == "" && p.Peserta.Status.Text == "" {
		return Result{}, ErrUnavailable
	}
	st := p.Peserta.Status
	return Result{Found: true, Active: st.Code == "0", Text: titleCase(st.Text, st.Code == "0")}, nil
}

func titleCase(s string, active bool) string {
	s = strings.TrimSpace(s)
	if s == "" {
		if active {
			return "Aktif"
		}
		return "Tidak aktif"
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// decrypt reverses the answer: AES-256-CBC under sha256(consId+secret+timestamp) (the IV is the key's first 16 bytes), then LZString.
func (c *Client) decrypt(b64, stamp string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", errLZ
	}
	key := sha256.Sum256([]byte(c.cfg.ConsID + c.cfg.SecretKey + stamp))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plain, raw)
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(plain) {
		return "", errLZ
	}
	return decompressURI(string(plain[:len(plain)-pad]))
}
