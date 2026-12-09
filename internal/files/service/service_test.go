package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/filestest"
	"github.com/sangmul/medikmu-backend/internal/files/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var pngBytes = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}, bytes.Repeat([]byte{1}, 40)...)
var pdfBytes = append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{2}, 40)...)

type env struct {
	svc     *service.Service
	store   *filestest.MemStore
	objects *filestest.Objects
	audit   *audit.Memory
	now     *time.Time
}

func newEnv() *env {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	e := &env{objects: filestest.NewObjects(), audit: &audit.Memory{}, now: &t0}
	clock := func() time.Time { return *e.now }
	e.store = filestest.NewMemStore(clock)
	e.svc = service.New(e.store, e.objects, e.audit, service.WithClock(clock))
	return e
}

func user(id string) authctx.Principal { return authctx.Principal{UserID: id} }

func in(purpose, ct string, data []byte) service.DeclareInput {
	sum := sha256.Sum256(data)
	return service.DeclareInput{Purpose: purpose, FileName: "doc.bin", ContentType: ct, SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
}

// upload declares, "uploads" and completes a file.
func (e *env) upload(t *testing.T, who authctx.Principal, purpose, ct string, data []byte) domain.File {
	t.Helper()
	d, err := e.svc.Declare(context.Background(), who, in(purpose, ct, data))
	if err != nil {
		t.Fatalf("declare: %v", err)
	}
	e.objects.Put(d.File.StorageKey, ct, data)
	f, err := e.svc.Complete(context.Background(), who, d.File.ID)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	return f
}

func TestDeclareValidatesPerPurpose(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	big := in(domain.PurposeAvatar, "image/png", pngBytes)
	big.SizeBytes = 5<<20 + 1

	cases := []struct {
		name string
		in   service.DeclareInput
		want error
	}{
		{"pdf avatar", in(domain.PurposeAvatar, "application/pdf", pdfBytes), domain.ErrUnsupportedType},
		{"avatar too large", big, domain.ErrTooLarge},
		{"svg is never allowed", in(domain.PurposePermitDocument, "image/svg+xml", pngBytes), domain.ErrUnsupportedType},
	}
	for _, c := range cases {
		if _, err := e.svc.Declare(ctx, user("u1"), c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
	bad := []service.DeclareInput{
		{Purpose: "nope", FileName: "a.png", ContentType: "image/png", SizeBytes: 5, SHA256: strings.Repeat("a", 64)},
		{Purpose: domain.PurposeAvatar, FileName: "", ContentType: "image/png", SizeBytes: 5, SHA256: strings.Repeat("a", 64)},
		{Purpose: domain.PurposeAvatar, FileName: "a.png", ContentType: "image/png", SizeBytes: 0, SHA256: strings.Repeat("a", 64)},
		{Purpose: domain.PurposeAvatar, FileName: "a.png", ContentType: "image/png", SizeBytes: 5, SHA256: "xyz"},
	}
	for i, b := range bad {
		var ve *domain.ValidationError
		if _, err := e.svc.Declare(ctx, user("u1"), b); !errors.As(err, &ve) {
			t.Errorf("bad[%d]: %v", i, err)
		}
	}
	if _, err := e.svc.Declare(ctx, authctx.Principal{}, in(domain.PurposeAvatar, "image/png", pngBytes)); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("anonymous: %v", err)
	}
	if e.objects.Signed != 0 {
		t.Error("no URL may be signed for a rejected declaration")
	}
}

func TestStorageKeyAndNameAreSafe(t *testing.T) {
	e := newEnv()
	d, err := e.svc.Declare(context.Background(), user("u1"), service.DeclareInput{
		Purpose: domain.PurposeAvatar, FileName: `..\..\etc/Budi Santoso KTP.png`, ContentType: "image/png",
		SizeBytes: int64(len(pngBytes)), SHA256: strings.Repeat("ab", 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.File.FileName != "Budi Santoso KTP.png" {
		t.Errorf("path parts must be stripped: %q", d.File.FileName)
	}
	if !strings.HasPrefix(d.File.StorageKey, "f/") || strings.Contains(strings.ToLower(d.File.StorageKey), "budi") || strings.Contains(d.File.StorageKey, "u1") {
		t.Errorf("storage key must be random: %q", d.File.StorageKey)
	}
}

func TestCompleteChecksWhatWasUploaded(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	who := user("u1")

	// not uploaded yet
	d, _ := e.svc.Declare(ctx, who, in(domain.PurposeAvatar, "image/png", pngBytes))
	if _, err := e.svc.Complete(ctx, who, d.File.ID); !errors.Is(err, domain.ErrNotUploaded) {
		t.Fatalf("not uploaded: %v", err)
	}
	// someone else cannot complete it
	if _, err := e.svc.Complete(ctx, user("u2"), d.File.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other user: %v", err)
	}
	// good upload, completed twice (idempotent)
	e.objects.Put(d.File.StorageKey, "image/png", pngBytes)
	f, err := e.svc.Complete(ctx, who, d.File.ID)
	if err != nil || f.Status != domain.StatusReady {
		t.Fatalf("complete: %v %+v", err, f)
	}
	if _, err := e.svc.Complete(ctx, who, d.File.ID); err != nil {
		t.Fatalf("second complete: %v", err)
	}

	mismatches := map[string]struct {
		ct   string
		data []byte
	}{
		"wrong size":         {"image/png", pngBytes[:20]},
		"wrong content type": {"image/jpeg", pngBytes},
		"script as png":      {"image/png", []byte("<script>alert(1)</script>.................")},
	}
	for name, m := range mismatches {
		d, _ := e.svc.Declare(ctx, who, in(domain.PurposeAvatar, "image/png", pngBytes))
		e.objects.Put(d.File.StorageKey, m.ct, m.data)
		if _, err := e.svc.Complete(ctx, who, d.File.ID); !errors.Is(err, domain.ErrMismatch) {
			t.Errorf("%s: %v", name, err)
		}
		if e.objects.Has(d.File.StorageKey) || e.store.Status(d.File.ID) != domain.StatusDeleted {
			t.Errorf("%s: a mismatching object must be deleted", name)
		}
	}
}

func TestOtherUsersFileIsNotFound(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	f := e.upload(t, user("alice"), domain.PurposeMedicalDocument, "application/pdf", pdfBytes)

	if _, err := e.svc.Get(ctx, user("bob"), f.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if err := e.svc.Delete(ctx, user("bob"), f.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := e.svc.Get(ctx, user("alice"), "00000000-0000-4000-8000-999999999999", ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	signedBefore := e.objects.Signed
	_, _ = e.svc.Get(ctx, user("bob"), f.ID, "")
	if e.objects.Signed != signedBefore {
		t.Error("no URL may be signed for someone else's file")
	}
	if len(e.audit.Entries) != 0 {
		t.Error("a refused download must not be audited as a download")
	}
}

func TestPendingFileIsNotDownloadable(t *testing.T) {
	e := newEnv()
	d, _ := e.svc.Declare(context.Background(), user("u1"), in(domain.PurposeAvatar, "image/png", pngBytes))
	if _, err := e.svc.Get(context.Background(), user("u1"), d.File.ID, ""); !errors.Is(err, domain.ErrNotReady) {
		t.Fatalf("pending: %v", err)
	}
}

func TestMedicalDownloadIsAuditedWithoutFileName(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	who := authctx.Principal{UserID: "doc", FacilityID: "fac-1", Role: "doctor"}
	f := e.upload(t, who, domain.PurposeLabReport, "application/pdf", pdfBytes)
	d, err := e.svc.Get(ctx, who, f.ID, "attachment")
	if err != nil || !strings.Contains(d.URL, "attachment") || !d.ExpiresAt.Equal(e.now.Add(service.DefaultDownloadTTL)) {
		t.Fatalf("get: %v %+v", err, d)
	}
	if len(e.audit.Entries) != 1 {
		t.Fatalf("want 1 audit entry, got %d", len(e.audit.Entries))
	}
	en := e.audit.Entries[0]
	if en.Action != "file.download" || en.ResourceID != f.ID || en.ActorID != "doc" || en.FacilityID != "fac-1" || strings.Contains(en.Resource+en.Action, "doc.bin") {
		t.Fatalf("audit entry: %+v", en)
	}
	// avatars are not medical: no audit row
	a := e.upload(t, who, domain.PurposeAvatar, "image/png", pngBytes)
	_, _ = e.svc.Get(ctx, who, a.ID, "")
	if len(e.audit.Entries) != 1 {
		t.Error("avatar downloads are not audited")
	}
	// fail closed: if the audit write fails, no URL is issued
	e.audit.Err = errors.New("db down")
	signed := e.objects.Signed
	if _, err := e.svc.Get(ctx, who, f.ID, ""); err == nil || e.objects.Signed != signed {
		t.Fatalf("must fail closed, got %v", err)
	}
}

func TestFacilityAccessByPurpose(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	owner := user("owner")
	logo := e.upload(t, owner, domain.PurposeFacilityLogo, "image/png", pngBytes)
	permit := e.upload(t, owner, domain.PurposePermitDocument, "application/pdf", pdfBytes)
	if err := e.svc.AttachToFacility(ctx, "owner", "fac-1", domain.PurposeFacilityLogo, []string{logo.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AttachToFacility(ctx, "owner", "fac-1", domain.PurposePermitDocument, []string{permit.ID}); err != nil {
		t.Fatal(err)
	}

	member := authctx.Principal{UserID: "nurse", FacilityID: "fac-1", Role: "nurse"}
	admin := authctx.Principal{UserID: "adm", FacilityID: "fac-1", Role: "admin"}
	other := authctx.Principal{UserID: "x", FacilityID: "fac-2", Role: "admin"}
	for _, c := range []struct {
		name string
		who  authctx.Principal
		file string
		ok   bool
	}{
		{"member reads logo", member, logo.ID, true},
		{"member cannot read permit", member, permit.ID, false},
		{"admin reads permit", admin, permit.ID, true},
		{"other facility cannot read logo", other, logo.ID, false},
		{"other facility cannot read permit", other, permit.ID, false},
		{"uploader still reads permit", owner, permit.ID, true},
	} {
		_, err := e.svc.Get(ctx, c.who, c.file, "")
		if c.ok != (err == nil) || (!c.ok && !errors.Is(err, domain.ErrNotFound)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// permit documents of a facility cannot be deleted; the admin may delete the logo
	if err := e.svc.Delete(ctx, owner, permit.ID); !errors.Is(err, domain.ErrInUse) {
		t.Errorf("delete permit: %v", err)
	}
	if err := e.svc.Delete(ctx, member, logo.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("member delete: %v", err)
	}
	if err := e.svc.Delete(ctx, other, logo.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility delete: %v", err)
	}
	if err := e.svc.Delete(ctx, admin, logo.ID); err != nil {
		t.Errorf("admin delete: %v", err)
	}
}

func TestAttachToFacilityIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	mine := e.upload(t, user("owner"), domain.PurposePermitDocument, "application/pdf", pdfBytes)
	theirs := e.upload(t, user("someone"), domain.PurposePermitDocument, "application/pdf", pdfBytes)
	if err := e.svc.AttachToFacility(ctx, "owner", "fac-1", domain.PurposePermitDocument, []string{mine.ID, theirs.ID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("someone else's file: %v", err)
	}
	if got, _ := e.store.ByID(ctx, mine.ID); got.FacilityID != "" {
		t.Fatal("nothing may be attached when one id is refused")
	}
	if err := e.svc.AttachToFacility(ctx, "owner", "fac-1", domain.PurposePermitDocument, nil); err != nil {
		t.Fatal(err)
	}
}

func TestParentModuleAuthorizerDecidesAttachedFiles(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	f := e.upload(t, user("patient"), domain.PurposeChatAttachment, "image/png", pngBytes)
	if err := e.svc.Attach(ctx, "patient", f.ID, "chat_message", "m1"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Attach(ctx, "patient", f.ID, "chat_message", "m2"); err == nil {
		t.Fatal("a file can only be attached once")
	}
	if err := e.svc.Attach(ctx, "intruder", f.ID, "chat_message", "m3"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("someone else's file: %v", err)
	}
	doctor := user("doctor")
	if _, err := e.svc.Get(ctx, doctor, f.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("no authorizer registered: %v", err)
	}
	e.svc.RegisterAuthorizer("chat_message", func(_ context.Context, who authctx.Principal, f domain.File) (bool, error) {
		return who.UserID == "doctor" && f.AttachedToID == "m1", nil
	})
	if _, err := e.svc.Get(ctx, doctor, f.ID, ""); err != nil {
		t.Fatalf("participant: %v", err)
	}
	if _, err := e.svc.Get(ctx, user("stranger"), f.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger: %v", err)
	}
	// attached files are retained
	if err := e.svc.Delete(ctx, user("patient"), f.ID); !errors.Is(err, domain.ErrInUse) {
		t.Fatalf("delete attached: %v", err)
	}
}

func TestAvatarCanBeDeletedEvenWhenAttached(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	f := e.upload(t, user("u"), domain.PurposeAvatar, "image/png", pngBytes)
	_ = e.svc.Attach(ctx, "u", f.ID, "profile", "u")
	if err := e.svc.Delete(ctx, user("u"), f.ID); err != nil {
		t.Fatal(err)
	}
	if e.objects.Has(f.StorageKey) {
		t.Fatal("object must be removed")
	}
	if _, err := e.svc.Get(ctx, user("u"), f.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted: %v", err)
	}
}

func TestSignedURLsExpireWithTheConfiguredTTL(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	d, _ := e.svc.Declare(ctx, user("u"), in(domain.PurposeAvatar, "image/png", pngBytes))
	if !d.Upload.ExpiresAt.Equal(e.now.Add(5 * time.Minute)) {
		t.Fatalf("upload expiry: %v", d.Upload.ExpiresAt)
	}
}

func TestSweepRemovesAbandonedUploads(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	who := user("u")
	pending, _ := e.svc.Declare(ctx, who, in(domain.PurposeAvatar, "image/png", pngBytes))
	e.objects.Put(pending.File.StorageKey, "image/png", pngBytes[:5])
	orphan := e.upload(t, who, domain.PurposeMedicalDocument, "application/pdf", pdfBytes)
	avatar := e.upload(t, who, domain.PurposeAvatar, "image/png", pngBytes)
	attached := e.upload(t, who, domain.PurposeChatAttachment, "image/png", pngBytes)
	_ = e.svc.Attach(ctx, "u", attached.ID, "chat_message", "m")

	if n, _ := e.svc.Sweep(ctx); n != 0 {
		t.Fatalf("fresh files must stay: %d", n)
	}
	*e.now = e.now.Add(2 * time.Hour)
	if n, _ := e.svc.Sweep(ctx); n != 1 || e.store.Status(pending.File.ID) != domain.StatusDeleted || e.objects.Has(pending.File.StorageKey) {
		t.Fatalf("pending upload must go after an hour (removed %d)", n)
	}
	*e.now = e.now.Add(25 * time.Hour)
	if n, _ := e.svc.Sweep(ctx); n != 1 || e.store.Status(orphan.ID) != domain.StatusDeleted {
		t.Fatalf("unattached ready file must go after a day (removed %d)", n)
	}
	if e.store.Status(avatar.ID) != domain.StatusReady || e.store.Status(attached.ID) != domain.StatusReady {
		t.Fatal("avatars and attached files are kept")
	}
}

func TestUploadedReturnsOnlyTheCallersReadyUnattachedFile(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	alice := user("alice")
	f := e.upload(t, alice, domain.PurposeSketch, "image/png", pngBytes)
	got, err := e.svc.Uploaded(ctx, alice, f.ID)
	if err != nil || got.ID != f.ID || got.ContentType != "image/png" || got.Purpose != domain.PurposeSketch || got.SizeBytes != int64(len(pngBytes)) {
		t.Fatalf("own file: %+v %v", got, err)
	}
	signed := e.objects.Signed
	if _, err := e.svc.Uploaded(ctx, alice, f.ID); err != nil || e.objects.Signed != signed {
		t.Errorf("the check must not sign a URL: %v", err)
	}
	if len(e.audit.Entries) != 0 {
		t.Error("the check must not be audited as a download")
	}
	if _, err := e.svc.Uploaded(ctx, user("bob"), f.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("someone else's file: %v", err)
	}
	if _, err := e.svc.Uploaded(ctx, authctx.Principal{}, f.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("no user: %v", err)
	}
	pending, err := e.svc.Declare(ctx, alice, in(domain.PurposeSketch, "image/png", pngBytes))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Uploaded(ctx, alice, pending.File.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("pending file: %v", err)
	}
	if err := e.svc.Attach(ctx, "alice", f.ID, "sketch", "s-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Uploaded(ctx, alice, f.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("attached file: %v", err)
	}
}
