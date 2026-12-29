package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	linkshttp "github.com/sangmul/medikmu-backend/internal/links/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	privacyhttp "github.com/sangmul/medikmu-backend/internal/privacy/http"
)

// TestPrivacyEndToEnd wires the privacy module as main does: the patient reads who opened their records, shows a code to a
// facility that is not treating them, and turns that facility's access off again.
func TestPrivacyEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{},
		linkshttp.New(stack.links, verify).Mount,
		privacyhttp.New(stack.privacy, verify, privacyhttp.WithLimiters(httpx.NewLimiter(6, 12), httpx.NewLimiter(60, 60))).Mount)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	exec := func(q string, args ...any) {
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	facA := one(`INSERT INTO facilities (name, kind, address, timezone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Asia/Jakarta') RETURNING id::text`)
	facB := one(`INSERT INTO facilities (name, kind, address, timezone) VALUES ('Klinik Lain', 'clinic', 'Jl. Lain', 'Asia/Jakarta') RETURNING id::text`)
	staff := func(token, name, role, fac string) string {
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, token+"@x.test", name)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, fac, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: fac, Role: role}
		return id
	}
	docA := staff("docA", "dr. Anindya Prameswari, Sp.A", "doctor", facA)
	staff("deskB", "Rina", "staff", facB)
	staff("pharB", "Apoteker", "pharmacist", facB)
	account := func(token string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-08-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-000231', 'Salsabila Nur', 'F', '2024-08-14', '081234565566', 'private', now()) RETURNING id::text`, facA)
	otherPatient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-000999', 'Orang Lain', 'M', '1990-01-01', '08120000', 'private', now()) RETURNING id::text`, facA)
	exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
		VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, memA, patient, facA, userA)

	do := func(method, path, token string, body any) (int, map[string]any, string, map[string][]string) {
		raw := ""
		if body != nil {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Body.String(), rec.Header()
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	// --- access log ---
	rec := func(fac, actor, role, action, resource, patientID string) {
		if err := au.Record(ctx, audit.Entry{FacilityID: fac, ActorID: actor, ActorRole: role, Action: action, Resource: resource, ResourceID: patientID, PatientID: patientID}); err != nil {
			t.Fatal(err)
		}
	}
	rec(facA, docA, "doctor", "patient.read", "patient", patient)
	rec(facA, docA, "doctor", "lab.result.read", "lab_result", patient)
	rec(facA, docA, "doctor", "appointment.list", "appointment", patient) // not part of the patient's log
	rec(facA, userA, "patient", "record.read", "record", patient)         // the patient's own read is omitted
	rec(facA, docA, "doctor", "patient.read", "patient", otherPatient)    // someone else's record
	rec(facA, docA, "doctor", "pdf.prescription", "prescription", patient)

	code, m, raw, h := do("GET", "/api/v1/me/access-log", "a", nil)
	if code != 200 || h["Cache-Control"][0] != "no-store" {
		t.Fatalf("log: %d %s", code, raw)
	}
	data := m["data"].([]any)
	if len(data) != 3 {
		t.Fatalf("want 3 entries (patient.read, lab.result.read, pdf.prescription): %s", raw)
	}
	first := data[0].(map[string]any) // newest first: the pdf
	actor := first["actor"].(map[string]any)
	if first["action"] != "export" || first["resource"] != "prescription" || first["basis"] != "treatment" || first["family_member_id"] != memA ||
		actor["name"] != "dr. Anindya Prameswari, Sp.A" || actor["role"] != "doctor" || actor["facility_name"] != "Klinik Sehat Bersama" {
		t.Errorf("first entry: %v", first)
	}
	for _, banned := range []string{docA, userA, "docA@x.test", "RM-000999", otherPatient} {
		if strings.Contains(raw, banned) {
			t.Errorf("the log leaks %q", banned)
		}
	}
	// Paging, date filters, ownership.
	code, m, _, _ = do("GET", "/api/v1/me/access-log?limit=2", "a", nil)
	if code != 200 || len(m["data"].([]any)) != 2 || m["next_cursor"] == nil {
		t.Fatalf("page 1: %d %v", code, m)
	}
	code, m2, _, _ := do("GET", "/api/v1/me/access-log?limit=2&cursor="+m["next_cursor"].(string), "a", nil)
	if code != 200 || len(m2["data"].([]any)) != 1 || m2["next_cursor"] != nil {
		t.Fatalf("page 2: %d %v", code, m2)
	}
	today := time.Now().In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02")
	if code, m, _, _ := do("GET", "/api/v1/me/access-log?from="+today+"&to="+today, "a", nil); code != 200 || len(m["data"].([]any)) != 3 {
		t.Errorf("today: %d %v", code, m)
	}
	if code, m, _, _ := do("GET", "/api/v1/me/access-log?to=2020-01-01", "a", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Errorf("long ago: %d %v", code, m)
	}
	for _, q := range []string{"?from=yesterday", "?limit=500", "?cursor=!!"} {
		if code, m, _, _ := do("GET", "/api/v1/me/access-log"+q, "a", nil); code != 422 || errCode(m) != "validation_failed" {
			t.Errorf("%s: %d %v", q, code, m)
		}
	}
	if code, m, _, _ := do("GET", "/api/v1/me/access-log?family_member_id="+memA, "b", nil); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("another account's member: %d %v", code, m)
	}
	if code, m, _, _ := do("GET", "/api/v1/me/access-log", "b", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Errorf("account B sees nothing of A: %d %v", code, m)
	}
	if code, _, _, _ := do("GET", "/api/v1/me/access-log", "docA", nil); code != 403 {
		t.Errorf("staff context: %d", code)
	}
	if code, _, _, _ := do("GET", "/api/v1/me/access-log", "nobody", nil); code != 401 {
		t.Errorf("anonymous: %d", code)
	}

	// --- grants, before any code: the treating facility only, locked ---
	code, m, raw, _ = do("GET", "/api/v1/me/sharing-grants?family_member_id="+memA, "a", nil)
	grants := m["data"].([]any)
	if code != 200 || len(grants) != 1 {
		t.Fatalf("grants: %d %s", code, raw)
	}
	treating := grants[0].(map[string]any)
	if treating["locked"] != true || treating["allowed"] != true || treating["access"] != "treating" || treating["grantee"].(map[string]any)["name"] != "Klinik Sehat Bersama" {
		t.Errorf("treating row: %v", treating)
	}
	if code, m, _, _ := do("PUT", "/api/v1/me/sharing-grants/"+treating["id"].(string), "a", map[string]any{"allowed": false}); code != 409 || errCode(m) != "grant_locked" {
		t.Errorf("turn off the treating facility: %d %v", code, m)
	}
	if code, m, _, _ := do("PUT", "/api/v1/me/sharing-grants/"+treating["id"].(string), "b", map[string]any{"allowed": false}); code != 404 || errCode(m) != "grant_not_found" {
		t.Errorf("stranger on the treating row: %d %v", code, m)
	}
	if code, _, _, _ := do("GET", "/api/v1/me/sharing-grants?family_member_id="+memA, "b", nil); code != 404 {
		t.Errorf("stranger lists grants: %d", code)
	}
	if code, _, _, _ := do("GET", "/api/v1/me/sharing-grants", "a", nil); code != 422 {
		t.Errorf("member is required: %d", code)
	}

	// --- codes ---
	if code, m, _, _ := do("POST", "/api/v1/me/sharing-codes", "b", map[string]any{"family_member_id": memA, "scope": "kia"}); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("stranger's code: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/me/sharing-codes", "a", map[string]any{"family_member_id": memA, "scope": "everything"}); code != 422 {
		t.Errorf("scope: %d %v", code, m)
	}
	code, m, raw, _ = do("POST", "/api/v1/me/sharing-codes", "a", map[string]any{"family_member_id": memA, "scope": "kia"})
	shown, _ := m["code"].(string)
	if code != 201 || len(shown) != 13 || !strings.HasPrefix(shown, "KIA-") || m["scope"] != "kia" {
		t.Fatalf("code: %d %s", code, raw)
	}
	if strings.Contains(one(`SELECT encode(code_hash, 'hex') FROM sharing_codes LIMIT 1`), strings.ReplaceAll(shown, "-", "")) {
		t.Error("the code is stored in clear")
	}
	if code, _, _, _ := do("POST", "/api/v1/sharing-codes/redeem", "a", map[string]any{"code": shown}); code != 403 {
		t.Errorf("patient redeems: %d", code)
	}
	if code, _, _, _ := do("POST", "/api/v1/sharing-codes/redeem", "pharB", map[string]any{"code": shown}); code != 403 {
		t.Errorf("pharmacist redeems: %d", code)
	}
	allowed := func(fac string) bool {
		ok, err := stack.privacy.Allowed(ctx, fac, memA, "kia")
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !allowed(facA) || allowed(facB) {
		t.Fatalf("before redeeming: treating=%v other=%v", allowed(facA), allowed(facB))
	}
	code, m, raw, _ = do("POST", "/api/v1/sharing-codes/redeem", "deskB", map[string]any{"code": strings.ToLower(shown)})
	if code != 200 || m["scope"] != "kia" || m["access"] != "read" || m["patient"].(map[string]any)["full_name"] != "Salsabila Nur" || m["patient"].(map[string]any)["birth_date"] != "2024-08-14" {
		t.Fatalf("redeem: %d %s", code, raw)
	}
	for _, banned := range []string{memA, userA, "RM-000231"} {
		if strings.Contains(raw, banned) {
			t.Errorf("the redeem answer leaks %q", banned)
		}
	}
	// Single use; wrong and malformed codes are the same answer.
	var bodies []string
	for _, c := range []string{shown, "KIA-0000-0000", "nonsense", ""} {
		code, m, raw, _ := do("POST", "/api/v1/sharing-codes/redeem", "deskB", map[string]any{"code": c})
		if code != 404 || errCode(m) != "code_invalid" {
			t.Errorf("%q: %d %s", c, code, raw)
		}
		bodies = append(bodies, raw)
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Errorf("invalid codes answer differently: %q vs %q", b, bodies[0])
		}
	}
	if !allowed(facB) {
		t.Fatal("facility B may open the book after the redeem")
	}
	if ok, _ := stack.privacy.Allowed(ctx, facB, memA, "records"); ok {
		t.Error("a kia grant does not open the records")
	}
	if ok, _ := stack.privacy.Allowed(ctx, facB, memB, "kia"); ok {
		t.Error("nor another member's book")
	}

	// The patient sees the grant and the access, and turns it off: the grantee's next check fails.
	code, m, raw, _ = do("GET", "/api/v1/me/sharing-grants?family_member_id="+memA, "a", nil)
	grants = m["data"].([]any)
	if code != 200 || len(grants) != 2 {
		t.Fatalf("grants after redeem: %d %s", code, raw)
	}
	grant := grants[1].(map[string]any)
	if grant["allowed"] != true || grant["locked"] != false || grant["scope"] != "kia" || grant["grantee"].(map[string]any)["name"] != "Klinik Lain" {
		t.Errorf("grant: %v", grant)
	}
	code, m, _, _ = do("GET", "/api/v1/me/access-log", "a", nil)
	redeemed := m["data"].([]any)[0].(map[string]any)
	if code != 200 || redeemed["basis"] != "patient_grant" || redeemed["resource"] != "kia_book" || redeemed["actor"].(map[string]any)["facility_name"] != "Klinik Lain" {
		t.Errorf("the redeem shows in the log: %d %v", code, redeemed)
	}
	if code, m, _, _ := do("PUT", "/api/v1/me/sharing-grants/"+grant["id"].(string), "b", map[string]any{"allowed": false}); code != 404 || errCode(m) != "grant_not_found" {
		t.Errorf("stranger turns it off: %d %v", code, m)
	}
	if !allowed(facB) {
		t.Fatal("a stranger's attempt must not change anything")
	}
	if code, m, _, _ := do("PUT", "/api/v1/me/sharing-grants/"+grant["id"].(string), "a", map[string]any{}); code != 422 {
		t.Errorf("missing allowed: %d %v", code, m)
	}
	if code, m, _, _ := do("PUT", "/api/v1/me/sharing-grants/"+grant["id"].(string), "a", map[string]any{"allowed": false}); code != 200 || m["allowed"] != false {
		t.Fatalf("turn off: %d %v", code, m)
	}
	if allowed(facB) {
		t.Error("turning the grant off must block the grantee's next request")
	}
	if !allowed(facA) {
		t.Error("the treating facility keeps its access")
	}
	// A new code from the patient turns it back on; an older unused code stops working when a new one is made.
	_, m, _, _ = do("POST", "/api/v1/me/sharing-codes", "a", map[string]any{"family_member_id": memA, "scope": "kia"})
	old := m["code"].(string)
	_, m, _, _ = do("POST", "/api/v1/me/sharing-codes", "a", map[string]any{"family_member_id": memA, "scope": "kia"})
	fresh := m["code"].(string)
	if code, _, _, _ := do("POST", "/api/v1/sharing-codes/redeem", "deskB", map[string]any{"code": old}); code != 404 {
		t.Errorf("a retired code: %d", code)
	}
	if code, _, _, _ := do("POST", "/api/v1/sharing-codes/redeem", "deskB", map[string]any{"code": fresh}); code != 200 || !allowed(facB) {
		t.Errorf("a new code re-enables: %d", code)
	}
	// An expired code is the same invalid answer.
	_, m, _, _ = do("POST", "/api/v1/me/sharing-codes", "a", map[string]any{"family_member_id": memA, "scope": "all"})
	exec(`UPDATE sharing_codes SET expires_at = now() - interval '1 minute' WHERE redeemed_at IS NULL`)
	if code, m2, _, _ := do("POST", "/api/v1/sharing-codes/redeem", "deskB", map[string]any{"code": m["code"]}); code != 404 || errCode(m2) != "code_invalid" {
		t.Errorf("expired: %d %v", code, m2)
	}
	// The redeem is rate limited per staff user (burst 6 here).
	var limited bool
	for i := 0; i < 10; i++ {
		if code, _, _, h := do("POST", "/api/v1/sharing-codes/redeem", "deskB", map[string]any{"code": "KIA-1111-1111"}); code == 429 {
			limited = len(h["Retry-After"]) == 1
			break
		}
	}
	if !limited {
		t.Error("redeem is not rate limited")
	}

	// Audit rows hold ids and enums, never the code or names.
	rows, err := pool.Query(ctx, `SELECT action, coalesce(metadata::text, '') FROM audit_logs WHERE action LIKE 'sharing_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var action, meta string
		if err := rows.Scan(&action, &meta); err != nil {
			t.Fatal(err)
		}
		seen[action]++
		for _, banned := range []string{strings.ReplaceAll(shown, "-", ""), shown, "Salsabila", "Klinik"} {
			if strings.Contains(meta, banned) {
				t.Errorf("audit %s holds %q", action, banned)
			}
		}
	}
	if seen["sharing_code.create"] != 4 || seen["sharing_code.redeem"] != 2 || seen["sharing_grant.update"] != 1 {
		t.Errorf("audit actions: %v", seen)
	}
}
