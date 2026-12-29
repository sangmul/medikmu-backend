package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/filestest"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	filesstore "github.com/sangmul/medikmu-backend/internal/files/store"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestSketchesEndToEnd wires sketches as main does: the real files service stores and signs the image, the records
// module claims it and answers who may download it (the files Authorizer), and the VisitLinks adapter puts the sketch
// ids on GET /records/{id}.
func TestSketchesEndToEnd(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{},
		appointmentshttp.New(stack.appointments, verify).Mount,
		appointmentshttp.NewVisits(stack.appointments, verify).Mount,
		patientshttp.New(stack.patients, verify).Mount,
		recordshttp.New(stack.records, verify).Mount)

	var facA, facB string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`).Scan(&facA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`).Scan(&facB); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role, name string) (string, string) {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id, "token-" + email
	}
	docID, doc := login("anindya@a.test", facA, "doctor", "dr. Anindya Prameswari, Sp.A")
	doc2ID, doc2 := login("budi@a.test", facA, "doctor", "dr. Budi")
	_, front := login("rina@a.test", facA, "staff", "Rina")
	nurseID, nurse := login("dewi@a.test", facA, "nurse", "Nurse Dewi")
	docBID, docB := login("dokb@b.test", facB, "doctor", "dr. B")
	_, adminA := login("adm@a.test", facA, "admin", "Admin A")
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_profiles (facility_id, user_id, specialty) VALUES ($1, $2, 'pediatrics')`, facA, docID); err != nil {
		t.Fatal(err)
	}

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
	// upload runs the files module's own flow: declare, put the bytes, complete.
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}, make([]byte, 64)...)
	upload := func(userID, purpose string) string {
		who := authctx.Principal{UserID: userID}
		sum := sha256.Sum256(png)
		d, err := filesSvc.Declare(ctx, who, filesservice.DeclareInput{Purpose: purpose, FileName: "sketch.png", ContentType: "image/png", SizeBytes: int64(len(png)), SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			t.Fatalf("declare: %v", err)
		}
		objects.Put(d.File.StorageKey, "image/png", png)
		f, err := filesSvc.Complete(ctx, who, d.File.ID)
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		return f.ID
	}
	sketchJSON := func(file string, extra string) string {
		return fmt.Sprintf(`{"template_id":"face-front","title":"Sketch: Face, front","image_file_id":%q,"width":920,"height":690,%s"pins":[{"n":1,"x":412,"y":188,"color":"#c8451f","title":"Papules","note":"Papules, 14"}]}`, file, extra)
	}

	start := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Minute)
	res, err := stack.appointments.Book(ctx, bookInput(facA, docID, start))
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	visit := res.Appointment.ID
	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"private","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	if code, body := do("POST", "/api/v1/visits/"+visit+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patID)); code != 200 {
		t.Fatalf("check-in: %d %v", code, body)
	}
	code, rec := do("POST", "/api/v1/patients/"+patID+"/records", doc, fmt.Sprintf(`{"visit_id":"%s","sections":{"s":"Rash"}}`, visit))
	if code != 201 {
		t.Fatalf("record: %d %v", code, rec)
	}
	recID := rec["id"].(string)

	// Create: the image is the doctor's own upload; the sketch claims it.
	img := upload(docID, filesdomain.PurposeSketch)
	code, sk := do("POST", "/api/v1/patients/"+patID+"/sketches", doc, sketchJSON(img, fmt.Sprintf(`"visit_id":%q,"record_id":%q,`, visit, recID)))
	if code != 201 {
		t.Fatalf("create sketch: %d %v", code, sk)
	}
	skID := sk["id"].(string)
	if url, _ := sk["image_url"].(string); !strings.Contains(url, "memory://download/") {
		t.Errorf("image_url: %v", sk["image_url"])
	}
	var attachedType, attachedID string
	if err := pool.QueryRow(ctx, `SELECT attached_to_type, attached_to_id FROM files WHERE id = $1`, img).Scan(&attachedType, &attachedID); err != nil || attachedType != "sketch" || attachedID != skID {
		t.Fatalf("file claim: %q %q %v", attachedType, attachedID, err)
	}

	// Image rules end to end: a PDF, someone else's file, an avatar, an already used file.
	pdf := func() string {
		b := append([]byte("%PDF-1.7\n"), make([]byte, 32)...)
		sum := sha256.Sum256(b)
		d, err := filesSvc.Declare(ctx, authctx.Principal{UserID: docID}, filesservice.DeclareInput{Purpose: filesdomain.PurposeSketch, FileName: "x.pdf", ContentType: "application/pdf", SizeBytes: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			t.Fatal(err)
		}
		objects.Put(d.File.StorageKey, "application/pdf", b)
		if _, err := filesSvc.Complete(ctx, authctx.Principal{UserID: docID}, d.File.ID); err != nil {
			t.Fatal(err)
		}
		return d.File.ID
	}()
	for name, file := range map[string]string{"pdf": pdf, "another user's file": upload(doc2ID, filesdomain.PurposeSketch), "avatar": upload(docID, filesdomain.PurposeAvatar), "reused": img} {
		code, body := do("POST", "/api/v1/patients/"+patID+"/sketches", doc, sketchJSON(file, ""))
		if e, _ := body["error"].(map[string]any); code != 422 || e["code"] != "invalid_request" {
			t.Errorf("%s: %d %v", name, code, body)
		}
	}

	// VisitLinks: the note shows the sketch id (and only for the real, non-removed sketch).
	code, view := do("GET", "/api/v1/records/"+recID, doc2, "")
	if ids, _ := view["sketch_ids"].([]any); code != 200 || len(ids) != 1 || ids[0] != skID {
		t.Fatalf("sketch_ids: %d %v", code, view["sketch_ids"])
	}
	if ids := view["prescription_ids"].([]any); len(ids) != 0 {
		t.Errorf("prescription_ids: %v", ids)
	}

	// Signed URL ownership: the files module asks the records module. Doctors of the facility may download; others may not.
	for name, c := range map[string]struct {
		who  authctx.Principal
		want bool
	}{
		"uploader":                           {authctx.Principal{UserID: docID, FacilityID: facA, Role: "doctor"}, true},
		"another doctor of the clinic":       {authctx.Principal{UserID: doc2ID, FacilityID: facA, Role: "doctor"}, true},
		"doctor of another facility":         {authctx.Principal{UserID: docBID, FacilityID: facB, Role: "doctor"}, false},
		"nurse of the clinic":                {authctx.Principal{UserID: nurseID, FacilityID: facA, Role: "nurse"}, false},
		"doctor with A's id but B's session": {authctx.Principal{UserID: doc2ID, FacilityID: facB, Role: "doctor"}, false},
	} {
		_, err := filesSvc.Get(ctx, c.who, img, "inline")
		if c.want != (err == nil) || (!c.want && !errors.Is(err, filesdomain.ErrNotFound)) {
			t.Errorf("download as %s: %v", name, err)
		}
	}

	// API level isolation and roles.
	if code, _ := do("GET", "/api/v1/sketches/"+skID, docB, ""); code != 404 {
		t.Errorf("other facility get: %d", code)
	}
	if code, _ := do("GET", "/api/v1/patients/"+patID+"/sketches", docB, ""); code != 404 {
		t.Errorf("other facility list: %d", code)
	}
	if code, _ := do("GET", "/api/v1/sketches/"+skID, nurse, ""); code != 403 {
		t.Errorf("nurse get: %d", code)
	}
	code, list := do("GET", "/api/v1/patients/"+patID+"/sketches?template_id=face-front&limit=2", doc2, "")
	if data, _ := list["data"].([]any); code != 200 || len(data) != 1 {
		t.Fatalf("list: %d %v", code, list)
	}

	// Remove: the image is no longer downloadable, the id leaves the note.
	if code, _ := do("DELETE", "/api/v1/sketches/"+skID, doc2, ""); code != 403 {
		t.Errorf("another doctor removes: %d", code)
	}
	if code, _ := do("DELETE", "/api/v1/sketches/"+skID, adminA, ""); code != 204 {
		t.Errorf("admin removes: %d", code)
	}
	if _, err := filesSvc.Get(ctx, authctx.Principal{UserID: doc2ID, FacilityID: facA, Role: "doctor"}, img, "inline"); !errors.Is(err, filesdomain.ErrNotFound) {
		t.Errorf("download after removal: %v", err)
	}
	_, view = do("GET", "/api/v1/records/"+recID, doc2, "")
	if ids, _ := view["sketch_ids"].([]any); len(ids) != 0 {
		t.Errorf("removed sketch still linked: %v", ids)
	}

	// Audit rows exist, with ids only.
	rows, err := pool.Query(ctx, `SELECT action, metadata::text FROM audit_logs WHERE action LIKE 'sketch.%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var a, meta string
		if err := rows.Scan(&a, &meta); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, a)
		if strings.Contains(meta, "Papules") || strings.Contains(meta, "Sketch: Face") {
			t.Errorf("audit leaks sketch content: %s", meta)
		}
	}
	for _, want := range []string{"sketch.create", "sketch.read", "sketch.remove"} {
		if !slices.Contains(actions, want) {
			t.Errorf("no %s audit row (have %v)", want, actions)
		}
	}
}
