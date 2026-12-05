package filestest

import (
	"context"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/objstore"
)

// Objects is an in-memory objstore.Store for tests. Put simulates the client's upload.
type Objects struct {
	mu      sync.Mutex
	objects map[string]object
	Signed  int // number of signed uploads/downloads, to assert URLs are only issued when allowed
}

type object struct {
	data        []byte
	contentType string
}

// NewObjects returns an empty store.
func NewObjects() *Objects { return &Objects{objects: map[string]object{}} }

// Put stores bytes as if the client had uploaded them.
func (o *Objects) Put(key, contentType string, data []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.objects[key] = object{data: data, contentType: contentType}
}

// Has reports whether key exists.
func (o *Objects) Has(key string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.objects[key]
	return ok
}

func (o *Objects) SignUpload(spec objstore.UploadSpec, ttl time.Duration, now time.Time) (objstore.Upload, error) {
	o.mu.Lock()
	o.Signed++
	o.mu.Unlock()
	return objstore.Upload{Method: "PUT", URL: "memory://upload/" + spec.Key,
		Headers: map[string]string{"Content-Type": spec.ContentType}, ExpiresAt: now.Add(ttl)}, nil
}

func (o *Objects) SignDownload(key, _, _, disposition string, ttl time.Duration, now time.Time) (string, time.Time, error) {
	o.mu.Lock()
	o.Signed++
	o.mu.Unlock()
	return "memory://download/" + key + "?d=" + disposition, now.Add(ttl), nil
}

func (o *Objects) Stat(_ context.Context, key string) (objstore.Info, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	obj, ok := o.objects[key]
	if !ok {
		return objstore.Info{}, objstore.ErrNotFound
	}
	return objstore.Info{Size: int64(len(obj.data)), ContentType: obj.contentType}, nil
}

func (o *Objects) Head(_ context.Context, key string, n int) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	obj, ok := o.objects[key]
	if !ok {
		return nil, objstore.ErrNotFound
	}
	return obj.data[:min(n, len(obj.data))], nil
}

func (o *Objects) Delete(_ context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.objects, key)
	return nil
}
