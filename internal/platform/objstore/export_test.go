package objstore

import (
	"net/url"
	"time"
)

// PresignForTest exposes the signer with no extra headers or parameters, to check it against published vectors.
func PresignForTest(s *S3, method, key string, now time.Time, ttl time.Duration) string {
	return s.presign(method, s.cfg.PublicEndpoint, key, nil, url.Values{}, ttl, now)
}
