// Package objstore stores file bytes behind short-lived signed URLs. Clients upload and download directly;
// the API only signs URLs and inspects objects. Drivers: S3 (any S3-compatible service, SigV4) for real
// deployments and Local (a directory served by the API itself) for development and tests.
package objstore

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound means the object does not exist (yet).
var ErrNotFound = errors.New("object not found")

// Upload tells a client how to PUT the bytes. Headers must be sent exactly as given.
type Upload struct {
	Method    string
	URL       string
	Headers   map[string]string
	ExpiresAt time.Time
}

// Info is what the store knows about a stored object.
type Info struct {
	Size        int64
	ContentType string
}

// UploadSpec is what a signed upload is bound to: the object must have exactly this type and checksum
// and must not exceed MaxSize.
type UploadSpec struct {
	Key         string
	ContentType string
	SHA256Hex   string // lowercase hex of the content; the store makes the upload fail if the bytes differ
	MaxSize     int64
}

// Store is the object storage port.
type Store interface {
	// SignUpload returns a signed PUT for spec, valid for ttl.
	SignUpload(spec UploadSpec, ttl time.Duration, now time.Time) (Upload, error)
	// SignDownload returns a signed GET URL. contentType and fileName shape the response headers
	// (disposition is "inline" or "attachment").
	SignDownload(key, contentType, fileName, disposition string, ttl time.Duration, now time.Time) (url string, expiresAt time.Time, err error)
	// Stat returns size and content type, or ErrNotFound.
	Stat(ctx context.Context, key string) (Info, error)
	// Head returns up to n leading bytes (for magic-byte checks), or ErrNotFound.
	Head(ctx context.Context, key string, n int) ([]byte, error)
	// Delete removes the object; a missing object is not an error.
	Delete(ctx context.Context, key string) error
}
