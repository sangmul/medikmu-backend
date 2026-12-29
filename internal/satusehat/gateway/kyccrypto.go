package gateway

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// The identity verification (KYC) API takes and gives encrypted messages. The scheme is the one of the platform's reference library
// (kyc-library-php v2.0.0): a random AES-256-GCM key (12 byte nonce, laid out nonce | ciphertext | tag) seals the message, the AES key is
// wrapped with RSA-OAEP (SHA-256) under the platform's public key, and wrappedKey (256 bytes) | sealed message is Base64-encoded in 76
// column lines between BEGIN/END ENCRYPTED MESSAGE markers. The reply is built the same way for the RSA public key sent in the request.

const (
	beginTag   = "-----BEGIN ENCRYPTED MESSAGE-----"
	endTag     = "-----END ENCRYPTED MESSAGE-----"
	wrappedLen = 256 // an RSA-2048 block
	gcmNonce   = 12
)

// The platform's public keys, as published in its reference library.
const (
	kycKeyDevelopment = `-----BEGIN PUBLIC KEY-----
MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAwqoicEXIYWYV3PvLIdvB
qFkHn2IMhPGKTiB2XA56enpPb0UbI9oHoetRF41vfwMqfFsy5Yd5LABxMGyHJBbP
+3fk2/PIfv+7+9/dKK7h1CaRTeT4lzJBiUM81hkCFlZjVFyHUFtaNfvQeO2OYb7U
kK5JrdrB4sgf50gHikeDsyFUZD1o5JspdlfqDjANYAhfz3aam7kCjfYvjgneqkV8
pZDVqJpQA3MHAWBjGEJ+R8y03hs0aafWRfFG9AcyaA5Ct5waUOKHWWV9sv5DQXmb
EAoqcx0ZPzmHJDQYlihPW4FIvb93fMik+eW8eZF3A920DzuuFucpblWU9J9o5w+2
oQIDAQAB
-----END PUBLIC KEY-----`
	kycKeyProduction = `-----BEGIN PUBLIC KEY-----
MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAxLwvebfOrPLIODIxAwFp
4Qhksdtn7bEby5OhkQNLTdClGAbTe2tOO5Tiib9pcdruKxTodo481iGXTHR5033I
A5X55PegFeoY95NH5Noj6UUhyTFfRuwnhtGJgv9buTeBa4pLgHakfebqzKXr0Lce
/Ff1MnmQAdJTlvpOdVWJggsb26fD3cXyxQsbgtQYntmek2qvex/gPM9Nqa5qYrXx
8KuGuqHIFQa5t7UUH8WcxlLVRHWOtEQ3+Y6TQr8sIpSVszfhpjh9+Cag1EgaMzk+
HhAxMtXZgpyHffGHmPJ9eXbBO008tUzrE88fcuJ5pMF0LATO6ayXTKgZVU0WO/4e
iQIDAQAB
-----END PUBLIC KEY-----`
)

// parsePublicKey reads a PKIX PEM RSA public key.
func parsePublicKey(pemText string) (*rsa.PublicKey, error) {
	blk, _ := pem.Decode([]byte(strings.TrimSpace(pemText)))
	if blk == nil {
		return nil, errors.New("satusehat kyc: public key is not PEM")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("satusehat kyc public key: %w", err)
	}
	pub, ok := k.(*rsa.PublicKey)
	if !ok || pub.Size() != wrappedLen {
		return nil, errors.New("satusehat kyc: public key must be RSA-2048")
	}
	return pub, nil
}

// encryptMessage seals plaintext for the platform.
func encryptMessage(plaintext []byte, server *rsa.PublicKey) (string, error) {
	aesKey := make([]byte, 32)
	nonce := make([]byte, gcmNonce)
	if _, err := rand.Read(aesKey); err != nil {
		return "", fmt.Errorf("satusehat kyc: %w", err)
	}
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("satusehat kyc: %w", err)
	}
	wrapped, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, server, aesKey, nil)
	if err != nil {
		return "", fmt.Errorf("satusehat kyc wrap key: %w", err)
	}
	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", fmt.Errorf("satusehat kyc: %w", err)
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return "", fmt.Errorf("satusehat kyc: %w", err)
	}
	payload := append(wrapped, nonce...)
	payload = g.Seal(payload, nonce, plaintext, nil) // appends ciphertext | tag
	return formatMessage(payload), nil
}

// formatMessage Base64-encodes in 76 column lines, each ending in CRLF, between the markers.
func formatMessage(payload []byte) string {
	b64 := base64.StdEncoding.EncodeToString(payload)
	var sb strings.Builder
	sb.WriteString(beginTag + "\r\n")
	for len(b64) > 76 {
		sb.WriteString(b64[:76] + "\r\n")
		b64 = b64[76:]
	}
	sb.WriteString(b64 + "\r\n")
	sb.WriteString(endTag)
	return sb.String()
}

// isEncrypted reports whether a reply is an encrypted message.
func isEncrypted(body []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(body), []byte(beginTag))
}

// decryptMessage opens a message the platform sealed for our public key.
func decryptMessage(msg []byte, priv *rsa.PrivateKey) ([]byte, error) {
	s := strings.TrimSpace(string(msg))
	s = strings.TrimSuffix(strings.TrimPrefix(s, beginTag), endTag)
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil || len(raw) < wrappedLen+gcmNonce+16 {
		return nil, errors.New("satusehat kyc: malformed encrypted reply")
	}
	aesKey, err := rsa.DecryptOAEP(sha256.New(), nil, priv, raw[:wrappedLen], nil)
	if err != nil {
		return nil, errors.New("satusehat kyc: cannot unwrap the reply key")
	}
	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, errors.New("satusehat kyc: bad reply key")
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, errors.New("satusehat kyc: bad reply key")
	}
	body := raw[wrappedLen:]
	plain, err := g.Open(nil, body[:gcmNonce], body[gcmNonce:], nil)
	if err != nil {
		return nil, errors.New("satusehat kyc: reply does not authenticate")
	}
	return plain, nil
}
