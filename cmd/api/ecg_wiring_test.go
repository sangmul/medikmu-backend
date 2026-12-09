package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/filestest"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	filesstore "github.com/sangmul/medikmu-backend/internal/files/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestEcgFileEndToEnd wires the ECG device file as main does: the real files service stores and signs the printout,
// the records module claims it (attached_to_type "ecg") and answers who may download it (the files Authorizer).
func TestEcgFileEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	objects := filestest.NewObjects()
	filesSvc := filesservice.New(filesstore.New(pool), objects, audit.NewPostgres(pool))
	stack := newClinicalStack(pool, audit.NewPostgres(pool), filesSvc)
	srv := httpx.NewRouter(config.Config{}, recordshttp.New(stack.records, verify).Mount)

	var facA, facB, patID string
	one := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(&facA, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`)
	one(&facB, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`)
	one(&patID, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Salsabila', 'F', '1970-07-14', '0812', 'private', now()) RETURNING id::text`, facA)
	login := func(email, facility, role string) (string, string) {
		var id string
		one(&id, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $1) RETURNING id::text`, email)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id, "token-" + email
	}
	docID, doc := login("sinta@a.test", facA, "doctor")
	doc2ID, doc2 := login("budi@a.test", facA, "doctor")
	nurseID, _ := login("dewi@a.test", facA, "nurse")
	docBID, docB := login("dokb@b.test", facB, "doctor")

	do := func(method, path, token, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	upload := func(userID, purpose string) string {
		b := append([]byte("%PDF-1.7\n"), make([]byte, 32)...)
		who := authctx.Principal{UserID: userID}
		sum := sha256.Sum256(b)
		d, err := filesSvc.Declare(ctx, who, filesservice.DeclareInput{Purpose: purpose, FileName: "ecg.pdf", ContentType: "application/pdf", SizeBytes: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			t.Fatalf("declare: %v", err)
		}
		objects.Put(d.File.StorageKey, "application/pdf", b)
		f, err := filesSvc.Complete(ctx, who, d.File.ID)
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		return f.ID
	}
	ecgJSON := func(file string) string {
		return fmt.Sprintf(`{"rate_bpm":88,"pr_ms":168,"qrs_ms":96,"qtc_ms":438,"rhythm":"Sinus","inverted_t_leads":["V4"],"source_file_id":%q}`, file)
	}
	base := "/api/v1/patients/" + patID + "/ecg"

	file := upload(docID, filesdomain.PurposeMedicalDocument)
	code, e := do("POST", base, doc, ecgJSON(file))
	if code != 201 {
		t.Fatalf("create: %d %v", code, e)
	}
	ecgID := e["id"].(string)
	if url, _ := e["source_file_url"].(string); !strings.Contains(url, "memory://download/") {
		t.Errorf("source_file_url: %v", e["source_file_url"])
	}
	var attachedType, attachedID string
	if err := pool.QueryRow(ctx, `SELECT attached_to_type, attached_to_id FROM files WHERE id = $1`, file).Scan(&attachedType, &attachedID); err != nil || attachedType != "ecg" || attachedID != ecgID {
		t.Fatalf("file claim: %q %q %v", attachedType, attachedID, err)
	}

	// a reused file, someone else's file and a file of the wrong purpose are all the same 422
	for name, f := range map[string]string{"reused": file, "another user's file": upload(doc2ID, filesdomain.PurposeMedicalDocument), "wrong purpose": upload(docID, filesdomain.PurposeSketch)} {
		code, body := do("POST", base, doc, ecgJSON(f))
		if er, _ := body["error"].(map[string]any); code != 422 || er["code"] != "invalid_request" {
			t.Errorf("%s: %d %v", name, code, body)
		}
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM ecg_recordings`).Scan(&n)
	if n != 1 {
		t.Errorf("%d recordings; a refused request must leave none", n)
	}

	// who may download the printout: doctors of the recording's facility
	for name, c := range map[string]struct {
		who  authctx.Principal
		want bool
	}{
		"uploader":                     {authctx.Principal{UserID: docID, FacilityID: facA, Role: "doctor"}, true},
		"another doctor of the clinic": {authctx.Principal{UserID: doc2ID, FacilityID: facA, Role: "doctor"}, true},
		"doctor of another facility":   {authctx.Principal{UserID: docBID, FacilityID: facB, Role: "doctor"}, false},
		"nurse of the clinic":          {authctx.Principal{UserID: nurseID, FacilityID: facA, Role: "nurse"}, false},
	} {
		_, err := filesSvc.Get(ctx, c.who, file, "inline")
		if c.want != (err == nil) || (!c.want && !errors.Is(err, filesdomain.ErrNotFound)) {
			t.Errorf("download as %s: %v", name, err)
		}
	}
	if code, _ := do("GET", "/api/v1/ecg/"+ecgID, doc2, ""); code != 200 {
		t.Errorf("get: %d", code)
	}
	if code, _ := do("GET", "/api/v1/ecg/"+ecgID, docB, ""); code != 404 {
		t.Errorf("other facility get: %d", code)
	}
}
