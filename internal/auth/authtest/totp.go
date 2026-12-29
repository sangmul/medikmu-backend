package authtest

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // RFC 6238 uses HMAC-SHA1
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"time"
)

// TOTPCode is an independent RFC 6238 implementation for tests: the 6-digit code of a base32 secret at time at.
func TOTPCode(secretB32 string, at time.Time) string {
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secretB32))
	if err != nil {
		panic(err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(at.Unix()/30)) //nolint:gosec // test helper
	m := hmac.New(sha1.New, secret)                          //nolint:gosec // see import
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000)
}
