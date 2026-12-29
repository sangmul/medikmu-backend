// Package service implements the files use cases: declare an upload, complete it, download, delete, attach.
// Authorization happens here, never only in the handler.
package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/objstore"
)

// TTLs. Upload and download URLs are short-lived: a leaked URL stops working within minutes.
const (
	DefaultUploadTTL   = 5 * time.Minute
	DefaultDownloadTTL = 5 * time.Minute
	PendingMaxAge      = time.Hour
	UnattachedMaxAge   = 24 * time.Hour
)

// Authorizer decides whether the caller may read a file attached to a parent resource of the registered type.
// The parent module implements it through its own service, so files never reach into other modules' stores.
type Authorizer func(ctx context.Context, who authctx.Principal, f domain.File) (bool, error)

// Service holds the files use cases.
type Service struct {
	store         domain.Store
	objects       objstore.Store
	audit         audit.Recorder
	now           func() time.Time
	uploadTTL     time.Duration
	downloadTTL   time.Duration
	authorizers   map[string]Authorizer
	newKey        func() string
	pendingMaxAge time.Duration
}

// Option customizes a Service.
type Option func(*Service)

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithTTLs sets the signed URL lifetimes.
func WithTTLs(upload, download time.Duration) Option {
	return func(s *Service) { s.uploadTTL, s.downloadTTL = upload, download }
}

// New builds a Service.
func New(store domain.Store, objects objstore.Store, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{
		store: store, objects: objects, audit: rec, now: time.Now,
		uploadTTL: DefaultUploadTTL, downloadTTL: DefaultDownloadTTL,
		authorizers: map[string]Authorizer{}, pendingMaxAge: PendingMaxAge,
		newKey: func() string { return "f/" + randomID() },
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// RegisterAuthorizer lets a module decide who may read files attached to its resources. Call at start-up.
func (s *Service) RegisterAuthorizer(attachedType string, a Authorizer) {
	s.authorizers[attachedType] = a
}

// DeclareInput describes a file the caller wants to upload.
type DeclareInput struct {
	Purpose     string
	FileName    string
	ContentType string
	SizeBytes   int64
	SHA256      string
}

// Declared is a new pending file plus how to upload it.
type Declared struct {
	File   domain.File
	Upload objstore.Upload
}

// Declare validates the request against the purpose's rules, stores a pending file and signs an upload.
func (s *Service) Declare(ctx context.Context, who authctx.Principal, in DeclareInput) (Declared, error) {
	if who.UserID == "" {
		return Declared{}, domain.ErrForbidden
	}
	rule, ok := domain.Rules[in.Purpose]
	fields := map[string]string{}
	if !ok {
		fields["purpose"] = "tujuan berkas tidak dikenal"
	}
	name := cleanFileName(in.FileName)
	if name == "" {
		fields["file_name"] = "nama berkas wajib diisi (maksimal 200 karakter)"
	}
	sum := strings.ToLower(strings.TrimSpace(in.SHA256))
	if !isHex64(sum) {
		fields["sha256"] = "sha256 harus 64 karakter heksadesimal"
	}
	if in.SizeBytes <= 0 {
		fields["size_bytes"] = "ukuran berkas harus lebih dari 0"
	}
	if in.ContentType == "" {
		fields["content_type"] = "jenis berkas wajib diisi"
	}
	if len(fields) > 0 {
		return Declared{}, &domain.ValidationError{Fields: fields}
	}
	if !contains(rule.Types, in.ContentType) {
		return Declared{}, domain.ErrUnsupportedType
	}
	if in.SizeBytes > rule.MaxSize {
		return Declared{}, domain.ErrTooLarge
	}

	now := s.now()
	f, err := s.store.Insert(ctx, domain.File{
		OwnerUserID: who.UserID, Purpose: in.Purpose, StorageKey: s.newKey(), FileName: name,
		ContentType: in.ContentType, SizeBytes: in.SizeBytes, SHA256: sum, Status: domain.StatusPending,
	})
	if err != nil {
		return Declared{}, err
	}
	up, err := s.objects.SignUpload(objstore.UploadSpec{
		Key: f.StorageKey, ContentType: f.ContentType, SHA256Hex: f.SHA256, MaxSize: f.SizeBytes,
	}, s.uploadTTL, now)
	if err != nil {
		return Declared{}, fmt.Errorf("sign upload: %w", err)
	}
	return Declared{File: f, Upload: up}, nil
}

// Complete verifies the uploaded object (present, same size and type, magic bytes) and marks the file ready.
// A mismatch deletes the object. Idempotent for the uploader.
func (s *Service) Complete(ctx context.Context, who authctx.Principal, id string) (domain.File, error) {
	f, err := s.owned(ctx, who, id)
	if err != nil {
		return domain.File{}, err
	}
	if f.Status == domain.StatusReady {
		return f, nil
	}
	if f.Status != domain.StatusPending {
		return domain.File{}, domain.ErrNotFound
	}
	info, err := s.objects.Stat(ctx, f.StorageKey)
	if errors.Is(err, objstore.ErrNotFound) {
		return domain.File{}, domain.ErrNotUploaded
	}
	if err != nil {
		return domain.File{}, fmt.Errorf("stat object: %w", err)
	}
	head, err := s.objects.Head(ctx, f.StorageKey, 16)
	if errors.Is(err, objstore.ErrNotFound) {
		return domain.File{}, domain.ErrNotUploaded
	}
	if err != nil {
		return domain.File{}, fmt.Errorf("read object: %w", err)
	}
	if info.Size != f.SizeBytes || !sameType(info.ContentType, f.ContentType) || !magicMatches(f.ContentType, head) {
		if err := s.objects.Delete(ctx, f.StorageKey); err != nil {
			slog.Error("delete mismatched object failed", "file_id", f.ID, "error", err)
		}
		if err := s.store.MarkDeleted(ctx, f.ID); err != nil {
			return domain.File{}, err
		}
		return domain.File{}, domain.ErrMismatch
	}
	if _, err := s.store.MarkReady(ctx, f.ID); err != nil {
		return domain.File{}, err
	}
	f.Status = domain.StatusReady
	return f, nil
}

// Download is a file plus a short-lived URL.
type Download struct {
	File      domain.File
	URL       string
	ExpiresAt time.Time
}

// Get returns the file and a signed download URL if the caller may read it. Anything the caller may not
// see is ErrNotFound, never ErrForbidden.
func (s *Service) Get(ctx context.Context, who authctx.Principal, id, disposition string) (Download, error) {
	f, err := s.store.ByID(ctx, id)
	if err != nil {
		return Download{}, err
	}
	ok, err := s.canRead(ctx, who, f)
	if err != nil {
		return Download{}, err
	}
	if !ok || f.Status == domain.StatusDeleted {
		return Download{}, domain.ErrNotFound
	}
	if f.Status != domain.StatusReady {
		return Download{}, domain.ErrNotReady
	}
	if domain.Rules[f.Purpose].Medical {
		// Fail closed: no audit row, no URL. IDs only, never the file name.
		if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "file.download", Resource: "file", ResourceID: f.ID}); err != nil {
			return Download{}, fmt.Errorf("audit file.download: %w", err)
		}
	}
	url, exp, err := s.objects.SignDownload(f.StorageKey, f.ContentType, f.FileName, disposition, s.downloadTTL, s.now())
	if err != nil {
		return Download{}, fmt.Errorf("sign download: %w", err)
	}
	return Download{File: f, URL: url, ExpiresAt: exp}, nil
}

// Delete removes a file. The uploader may delete an unattached file (or an avatar); a facility admin may delete
// the facility's own files. Files in use (attached to a record, or a facility permit) cannot be deleted.
func (s *Service) Delete(ctx context.Context, who authctx.Principal, id string) error {
	f, err := s.store.ByID(ctx, id)
	if err != nil {
		return err
	}
	uploader := f.OwnerUserID == who.UserID
	facilityAdmin := f.FacilityID != "" && who.FacilityID == f.FacilityID && who.Role == "admin"
	if (!uploader && !facilityAdmin) || f.Status == domain.StatusDeleted {
		return domain.ErrNotFound
	}
	if f.AttachedToType != "" && f.Purpose != domain.PurposeAvatar {
		return domain.ErrInUse
	}
	if f.FacilityID != "" && f.Purpose == domain.PurposePermitDocument {
		return domain.ErrInUse
	}
	if err := s.objects.Delete(ctx, f.StorageKey); err != nil {
		return fmt.Errorf("delete object: %w", err)
	}
	return s.store.MarkDeleted(ctx, f.ID)
}

// Attach claims the owner's ready, unattached file for a parent resource (a chat message, a medical document...).
// Called by the owning module's service, never by an endpoint. The module has already authorized the caller.
func (s *Service) Attach(ctx context.Context, ownerUserID, fileID, attachedType, attachedID string) error {
	f, err := s.store.ByID(ctx, fileID)
	if err != nil {
		return err
	}
	if f.OwnerUserID != ownerUserID {
		return domain.ErrNotFound
	}
	if f.Status != domain.StatusReady {
		return domain.ErrNotAttachableNow
	}
	return s.store.Attach(ctx, fileID, ownerUserID, attachedType, attachedID)
}

// Uploaded returns the metadata of a file the caller uploaded that is ready and not yet attached to anything: what a
// module needs to validate a file id before it claims it with Attach. It signs no URL and writes no audit row.
// Anything else (someone else's file, pending, attached, deleted) is ErrNotFound.
func (s *Service) Uploaded(ctx context.Context, who authctx.Principal, id string) (domain.File, error) {
	f, err := s.owned(ctx, who, id)
	if err != nil {
		return domain.File{}, err
	}
	if f.Status != domain.StatusReady || f.Attached() {
		return domain.File{}, domain.ErrNotFound
	}
	return f, nil
}

// AttachToFacility moves the owner's ready uploads of one purpose (permit documents, the logo) to a facility, all or
// nothing. Files already belonging to that facility are accepted again. Called by the facilities service.
// Anything else (someone else's file, another purpose, not ready, another facility's) is ErrNotFound.
func (s *Service) AttachToFacility(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	return s.store.AttachToFacility(ctx, ownerUserID, facilityID, purpose, fileIDs)
}

// CheckAttachable reports whether AttachToFacility would accept the files, without changing anything. The facilities
// service validates a whole request with it before creating a facility. facilityID is "" for a facility not yet created.
func (s *Service) CheckAttachable(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	return s.store.CheckAttachable(ctx, ownerUserID, facilityID, purpose, fileIDs)
}

// DownloadURL returns a short-lived URL for a file the caller may read (for example a facility logo).
func (s *Service) DownloadURL(ctx context.Context, who authctx.Principal, fileID string) (string, error) {
	d, err := s.Get(ctx, who, fileID, "inline")
	if err != nil {
		return "", err
	}
	return d.URL, nil
}

// Sweep deletes abandoned uploads: pending ones past PendingMaxAge and unattached ready ones past UnattachedMaxAge.
// It returns how many were removed. Run it periodically.
func (s *Service) Sweep(ctx context.Context) (int, error) {
	now := s.now()
	stale, err := s.store.Stale(ctx, now.Add(-s.pendingMaxAge), now.Add(-UnattachedMaxAge), 200)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range stale {
		if err := s.objects.Delete(ctx, f.StorageKey); err != nil {
			slog.Error("sweep: delete object failed", "file_id", f.ID, "error", err)
			continue
		}
		if err := s.store.MarkDeleted(ctx, f.ID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// owned loads a file the caller uploaded; everything else is ErrNotFound.
func (s *Service) owned(ctx context.Context, who authctx.Principal, id string) (domain.File, error) {
	f, err := s.store.ByID(ctx, id)
	if err != nil {
		return domain.File{}, err
	}
	if f.OwnerUserID != who.UserID || who.UserID == "" {
		return domain.File{}, domain.ErrNotFound
	}
	return f, nil
}

// canRead implements access by purpose: the uploader always; members of the owning facility for logos and
// photos; facility admins for permit documents; the parent module (Authorizer) for everything attached.
func (s *Service) canRead(ctx context.Context, who authctx.Principal, f domain.File) (bool, error) {
	if who.UserID != "" && f.OwnerUserID == who.UserID {
		return true, nil
	}
	if f.FacilityID != "" && who.FacilityID == f.FacilityID {
		switch f.Purpose {
		case domain.PurposeFacilityLogo, domain.PurposePractitionerPhoto:
			return true, nil
		case domain.PurposePermitDocument:
			return who.Role == "admin", nil
		}
	}
	if f.AttachedToType != "" {
		if a, ok := s.authorizers[f.AttachedToType]; ok {
			return a(ctx, who, f)
		}
	}
	return false, nil
}

func cleanFileName(n string) string {
	n = path.Base(strings.ReplaceAll(strings.TrimSpace(n), `\`, "/"))
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, n)
	if n == "." || n == "/" || n == "" || utf8.RuneCountInString(n) > 200 {
		return ""
	}
	return n
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// sameType compares media types ignoring parameters ("image/png; charset=binary").
func sameType(got, want string) bool {
	got, _, _ = strings.Cut(got, ";")
	return strings.EqualFold(strings.TrimSpace(got), want)
}

// magicMatches checks the leading bytes against the declared type, so a script renamed to .png is rejected.
func magicMatches(contentType string, head []byte) bool {
	switch contentType {
	case "image/jpeg":
		return bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF})
	case "image/png":
		return bytes.HasPrefix(head, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	case "image/webp":
		return len(head) >= 12 && bytes.Equal(head[0:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP"))
	case "application/pdf":
		return bytes.HasPrefix(head, []byte("%PDF-"))
	}
	return false
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand unavailable: %v", err))
	}
	return fmt.Sprintf("%x", b)
}
