// Package gateway is the HTTP client of the SATUSEHAT platform: OAuth2 client credentials, patient lookup by NIK and FHIR
// transaction bundles. It keeps tokens in memory per client id and never logs a body, a NIK or a secret.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
)

// NIKSystem identifies a NIK in FHIR.
const NIKSystem = "https://fhir.kemkes.go.id/id/nik"

const maxBody = 4 << 20

// Config holds the two base URLs. Sandbox values are the defaults of the API configuration; production is the same shape.
type Config struct {
	AuthURL, FHIRURL string
	// KYCURL is the base of the identity verification API. Empty: the FHIR base with its /fhir-r4/v1 swapped for /kyc/v1.
	KYCURL string
}

// Client implements domain.Gateway.
type Client struct {
	cfg  Config
	http *http.Client
	now  func() time.Time

	mu     sync.Mutex
	tokens map[string]token
}

type token struct {
	value   string
	expires time.Time
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient overrides the HTTP client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// New returns a Client.
func New(cfg Config, opts ...Option) *Client {
	cfg.AuthURL, cfg.FHIRURL, cfg.KYCURL = strings.TrimRight(cfg.AuthURL, "/"), strings.TrimRight(cfg.FHIRURL, "/"), strings.TrimRight(cfg.KYCURL, "/")
	if cfg.KYCURL == "" {
		cfg.KYCURL = strings.TrimSuffix(cfg.FHIRURL, "/fhir-r4/v1") + "/kyc/v1"
	}
	c := &Client{cfg: cfg, http: &http.Client{Timeout: 20 * time.Second}, now: time.Now, tokens: map[string]token{}}
	for _, o := range opts {
		o(c)
	}
	return c
}

var _ domain.Gateway = (*Client)(nil)

func fail(code string, retry bool) error { return &domain.GatewayError{Code: code, Retryable: retry} }

func (c *Client) do(req *http.Request) (int, []byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 0, nil, err
		}
		return 0, nil, fail(domain.CodeUnavailable, true)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, nil, fail(domain.CodeUnavailable, true)
	}
	return resp.StatusCode, b, nil
}

// bearer returns a valid access token, asking for a new one a minute before the old one ends.
func (c *Client) bearer(ctx context.Context, cr domain.Credentials) (string, error) {
	key := cr.OrganizationID + "|" + cr.ClientID
	c.mu.Lock()
	t, ok := c.tokens[key]
	c.mu.Unlock()
	if ok && c.now().Before(t.expires.Add(-time.Minute)) {
		return t.value, nil
	}
	form := url.Values{"client_id": {cr.ClientID}, "client_secret": {cr.ClientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.AuthURL+"/accesstoken?grant_type=client_credentials", strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("satusehat token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, body, err := c.do(req)
	if err != nil {
		return "", err
	}
	switch {
	case status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", fail(domain.CodeAuthFailed, false)
	case status != http.StatusOK:
		return "", fail(domain.CodeUnavailable, true)
	}
	var out struct {
		Access    string `json:"access_token"`
		ExpiresIn any    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Access == "" {
		return "", fail(domain.CodeUnavailable, true)
	}
	ttl := 3600 * time.Second
	switch v := out.ExpiresIn.(type) { // the platform sends the lifetime as a string
	case float64:
		ttl = time.Duration(v) * time.Second
	case string:
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			ttl = time.Duration(n) * time.Second
		}
	}
	c.mu.Lock()
	c.tokens[key] = token{value: out.Access, expires: c.now().Add(ttl)}
	c.mu.Unlock()
	return out.Access, nil
}

// forget drops a token the platform refused, so the next call asks for a new one.
func (c *Client) forget(cr domain.Credentials) {
	c.mu.Lock()
	delete(c.tokens, cr.OrganizationID+"|"+cr.ClientID)
	c.mu.Unlock()
}

// Token implements domain.Gateway.
//
// A token alone proves little: a client that is not linked to the FHIR API products (or belongs to another environment) still gets
// one and is refused on every data call. So the test also reads the facility's own Organization, which needs the same access as
// sending a visit does.
func (c *Client) Token(ctx context.Context, cr domain.Credentials) error {
	c.forget(cr)
	if _, err := c.bearer(ctx, cr); err != nil {
		return err
	}
	status, _, err := c.call(ctx, cr, http.MethodGet, "/Organization/"+url.PathEscape(cr.OrganizationID), nil)
	if err != nil {
		return err
	}
	return classify(status)
}

func (c *Client) call(ctx context.Context, cr domain.Credentials, method, path string, body any) (int, []byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := c.bearer(ctx, cr)
		if err != nil {
			return 0, nil, err
		}
		var rd io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return 0, nil, fmt.Errorf("satusehat marshal: %w", err)
			}
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.cfg.FHIRURL+path, rd)
		if err != nil {
			return 0, nil, fmt.Errorf("satusehat request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/fhir+json")
		if body != nil {
			req.Header.Set("Content-Type", "application/fhir+json")
		}
		status, b, err := c.do(req)
		if err != nil {
			return 0, nil, err
		}
		if status == http.StatusUnauthorized && attempt == 0 { // the token ended early: ask once more
			c.forget(cr)
			continue
		}
		return status, b, nil
	}
}

// find looks a person up by NIK. When the platform has several records for the NIK it takes the first active one.
func (c *Client) find(ctx context.Context, cr domain.Credentials, resource, nik, notFound string) (string, error) {
	q := url.Values{"identifier": {NIKSystem + "|" + nik}}
	status, body, err := c.call(ctx, cr, http.MethodGet, "/"+resource+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if err := classify(status); err != nil {
		return "", err
	}
	var b struct {
		Entry []struct {
			Resource struct {
				ID     string `json:"id"`
				Active *bool  `json:"active"`
			} `json:"resource"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		return "", fail(domain.CodeUnavailable, true)
	}
	for _, e := range b.Entry {
		if e.Resource.ID != "" && (e.Resource.Active == nil || *e.Resource.Active) {
			return e.Resource.ID, nil
		}
	}
	return "", fail(notFound, false)
}

// FindPatient implements domain.Gateway.
func (c *Client) FindPatient(ctx context.Context, cr domain.Credentials, nik string) (string, error) {
	return c.find(ctx, cr, "Patient", nik, domain.CodePatientNotFound)
}

// FindPractitioner implements domain.Gateway.
func (c *Client) FindPractitioner(ctx context.Context, cr domain.Credentials, nik string) (string, error) {
	return c.find(ctx, cr, "Practitioner", nik, domain.CodePractitionerNotFound)
}

// CreateLocation implements domain.Gateway: one Location for the whole facility, a room of the organisation.
func (c *Client) CreateLocation(ctx context.Context, cr domain.Credentials, key, name string) (string, error) {
	loc := map[string]any{
		"resourceType": "Location",
		"identifier":   []any{map[string]any{"system": "http://sys-ids.kemkes.go.id/location/" + cr.OrganizationID, "value": key}},
		"status":       "active", "name": name, "description": name, "mode": "instance",
		"physicalType":         map[string]any{"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/location-physical-type", "code": "ro", "display": "Room"}}},
		"managingOrganization": map[string]any{"reference": "Organization/" + cr.OrganizationID},
	}
	status, body, err := c.call(ctx, cr, http.MethodPost, "/Location", loc)
	if err != nil {
		return "", err
	}
	if err := classify(status); err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.ID == "" {
		return "", fail(domain.CodeUnavailable, true)
	}
	return out.ID, nil
}

// Submit implements domain.Gateway.
func (c *Client) Submit(ctx context.Context, cr domain.Credentials, bundle map[string]any) (string, error) {
	status, body, err := c.call(ctx, cr, http.MethodPost, "", bundle)
	if err != nil {
		return "", err
	}
	if err := classify(status); err != nil {
		return "", err
	}
	var b struct {
		Entry []struct {
			Response struct {
				Location   string `json:"location"`
				ResourceID string `json:"resourceID"`
			} `json:"response"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &b); err != nil || len(b.Entry) == 0 {
		return "", fail(domain.CodeUnavailable, true)
	}
	r := b.Entry[0].Response
	if r.ResourceID != "" {
		return r.ResourceID, nil
	}
	// Encounter/<id>/_history/<n>
	if parts := strings.Split(r.Location, "/"); len(parts) >= 2 && parts[1] != "" {
		return parts[1], nil
	}
	return "", fail(domain.CodeUnavailable, true)
}

func classify(status int) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fail(domain.CodeAuthFailed, false)
	case status == http.StatusTooManyRequests || status >= 500:
		return fail(domain.CodeUnavailable, true)
	default:
		return fail(domain.CodeRejected, false)
	}
}

// kyc posts JSON to the identity verification API with the facility's token.
func (c *Client) kyc(ctx context.Context, cr domain.Credentials, path string, body any) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, fmt.Errorf("satusehat marshal: %w", err)
	}
	for attempt := 0; ; attempt++ {
		tok, err := c.bearer(ctx, cr)
		if err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.KYCURL+path, bytes.NewReader(raw))
		if err != nil {
			return 0, nil, fmt.Errorf("satusehat request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		status, b, err := c.do(req)
		if err != nil {
			return 0, nil, err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			c.forget(cr)
			continue
		}
		return status, b, nil
	}
}

// kycRejected reports whether a KYC reply that arrived as HTTP 200 carries an error in its metadata (the platform answers
// {"metadata":{"code":"400",...}} for a message it cannot decrypt).
func kycRejected(body []byte) bool {
	var m struct {
		Metadata struct {
			Code json.Number `json:"code"`
		} `json:"metadata"`
	}
	if json.Unmarshal(body, &m) != nil || m.Metadata.Code == "" {
		return false
	}
	n, err := m.Metadata.Code.Int64()
	return err == nil && n >= 300
}

// KYCChallenge implements domain.Gateway.
func (c *Client) KYCChallenge(ctx context.Context, cr domain.Credentials, nik, name string) (domain.KYCChallenge, error) {
	status, body, err := c.kyc(ctx, cr, "/challenge-code", map[string]any{
		"metadata": map[string]any{"method": "request_per_nik"},
		"data":     map[string]any{"nik": nik, "name": name},
	})
	if err != nil {
		return domain.KYCChallenge{}, err
	}
	if err := classify(status); err != nil {
		return domain.KYCChallenge{}, err
	}
	if kycRejected(body) {
		return domain.KYCChallenge{}, fail(domain.CodeRejected, false)
	}
	var out struct {
		Data struct {
			IHS     string      `json:"ihs_number"`
			Code    json.Number `json:"challenge_code"`
			Expired string      `json:"expired_timestamp"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Data.Code == "" {
		return domain.KYCChallenge{}, fail(domain.CodeUnavailable, true)
	}
	exp, _ := time.Parse(time.RFC3339, out.Data.Expired)
	return domain.KYCChallenge{IHS: out.Data.IHS, Code: out.Data.Code.String(), Expires: exp}, nil
}

// KYCValidationURL implements domain.Gateway. The request is sent unencrypted, which the platform's documentation allows; its
// public_key field is a throw-away RSA key, because no encrypted reply is asked for.
func (c *Client) KYCValidationURL(ctx context.Context, cr domain.Credentials, agentName, agentNIK string) (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", fmt.Errorf("satusehat kyc key: %w", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", fmt.Errorf("satusehat kyc key: %w", err)
	}
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	status, body, err := c.kyc(ctx, cr, "/generate-url", map[string]any{"agent_name": agentName, "agent_nik": agentNIK, "public_key": pub})
	if err != nil {
		return "", err
	}
	if err := classify(status); err != nil {
		return "", err
	}
	if kycRejected(body) {
		return "", fail(domain.CodeRejected, false)
	}
	var out struct {
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || !strings.HasPrefix(out.Data.URL, "https://") {
		return "", fail(domain.CodeUnavailable, true)
	}
	return out.Data.URL, nil
}
