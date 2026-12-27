package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	chathttp "github.com/sangmul/medikmu-backend/internal/chat/http"
	chatservice "github.com/sangmul/medikmu-backend/internal/chat/service"
	chatstore "github.com/sangmul/medikmu-backend/internal/chat/store"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	directorystore "github.com/sangmul/medikmu-backend/internal/directory/store"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/filestest"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	filesstore "github.com/sangmul/medikmu-backend/internal/files/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestChatEndToEnd wires the chat as main does: the directory resolves the doctor, the family module the member, the
// appointments the booking rule, the files module the attachments.
func TestChatEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	dirSvc := directoryservice.New(directorystore.New(pool), directorySlots{stack.schedule})
	familySvc := familyservice.New(familystore.New(pool))
	objects := filestest.NewObjects()
	filesSvc := filesservice.New(filesstore.New(pool), objects, au)
	svc := chatservice.New(chatstore.New(pool), chatDoctors{dirSvc}, chatMembers{familySvc}, chatBookings{stack.appointments, dirSvc}, au,
		chatservice.WithFiles(chatFiles{filesSvc}), chatservice.WithLabs(chatLabs{stack.labs, stack.links}))
	filesSvc.RegisterAuthorizer(chatMessageAttachedType, func(ctx context.Context, who authctx.Principal, f filesdomain.File) (bool, error) {
		return svc.CanReadFile(ctx, who, f.AttachedToID)
	})
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, chathttp.New(svc, verify).Mount)
	limited := httpx.NewRouter(config.Config{}, chathttp.New(svc, verify, chathttp.WithSendLimiter(httpx.NewLimiter(1, 1))).Mount)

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
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat', 'clinic', 'Jl. A', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Lain', 'clinic', 'Jl. B', 'Jakarta', 'Asia/Jakarta', '+62217000002') RETURNING id::text`)
	staff := func(token, email, name, f, role string) string {
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	docUser := staff("doc", "doc@x.test", "dr. Anindya", fac, "doctor")
	otherDoc := staff("doc2", "doc2@x.test", "dr. Budi", fac, "doctor")
	staff("admin", "admin@x.test", "Admin Klinik", fac, "admin")
	staff("outsider", "out@x.test", "Dokter Klinik Lain", fac2, "doctor")
	profile := func(user string) string {
		return one(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, bookable, listed_publicly) VALUES ($1, $2, 'pediatrics', true, true) RETURNING id::text`, fac, user)
	}
	prof, prof2 := profile(docUser), profile(otherDoc)
	n := 0
	parent := func(token string) (user, member string) {
		n++
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Ibu Uji') RETURNING id::text`, fmt.Sprintf("p%d@x.test", n))
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-07-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := parent("a")
	_, memB := parent("b")
	booking := func(user, member, doctor, status string, minute int) {
		exec(`INSERT INTO appointments (facility_id, doctor_user_id, requested_patient, booked_by_user_id, family_member_id, starts_at, minutes, status, source)
			VALUES ($1, $2, '{"full_name":"x"}', $3, $4, now() + ($5 || ' hours')::interval, 30, $6, 'booking')`, fac, doctor, user, member, fmt.Sprint(minute), status)
	}

	do := func(h http.Handler, method, path, token string, body any) (int, map[string]any) {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	api := func(method, path, token string, body any) (int, map[string]any) {
		return do(srv, method, path, token, body)
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	// Opening a chat: the rule is a booking with the doctor that is not cancelled, for a member the caller owns.
	start := func(token, doctor, member string) (int, map[string]any) {
		return api("POST", "/api/v1/conversations", token, map[string]any{"doctor_id": doctor, "family_member_id": member})
	}
	if code, m := start("a", prof, memA); code != 403 || errCode(m) != "chat_not_allowed" {
		t.Fatalf("no booking: %d %v", code, m)
	}
	booking(userA, memA, docUser, "cancelled", 5)
	if code, m := start("a", prof, memA); code != 403 || errCode(m) != "chat_not_allowed" {
		t.Fatalf("cancelled booking only: %d %v", code, m)
	}
	if code, m := start("a", "00000000-0000-0000-0000-000000000001", memA); code != 404 || errCode(m) != "doctor_not_found" {
		t.Fatalf("unknown doctor: %d %v", code, m)
	}
	if code, m := start("a", prof, memB); code != 404 || errCode(m) != "family_member_not_found" {
		t.Fatalf("someone else's member: %d %v", code, m)
	}
	if code, m := start("doc", prof, memA); code != 422 {
		t.Fatalf("staff must name a patient, not a family member: %d %v", code, m)
	}
	booking(userA, memA, docUser, "booked", 24)
	code, conv := start("a", prof, memA)
	if code != 201 || conv["status"] != "open" || conv["can_send"] != true || conv["unread_count"] != float64(0) {
		t.Fatalf("start: %d %v", code, conv)
	}
	id := conv["id"].(string)
	if d, _ := conv["doctor"].(map[string]any); d["id"] != prof || d["name"] != "dr. Anindya" {
		t.Errorf("doctor: %v", d)
	}
	if code, again := start("a", prof, memA); code != 200 || again["id"] != id {
		t.Fatalf("idempotent start: %d %v", code, again)
	}
	if code, m := start("a", prof2, memA); code != 403 {
		t.Fatalf("a booking with another doctor does not open a chat: %d %v", code, m)
	}

	// Messages: idempotent by client_message_id, unread counts per side, read once.
	cid := "11111111-1111-4111-8111-111111111111"
	send := func(token, conv string, body map[string]any) (int, map[string]any) {
		return api("POST", "/api/v1/conversations/"+conv+"/messages", token, body)
	}
	code, m1 := send("a", id, map[string]any{"type": "text", "text": "Anak saya demam sejak semalam", "client_message_id": cid})
	if code != 201 || m1["mine"] != true || m1["read_at"] != nil {
		t.Fatalf("send: %d %v", code, m1)
	}
	if code, again := send("a", id, map[string]any{"type": "text", "text": "Anak saya demam sejak semalam", "client_message_id": cid}); code != 200 || again["id"] != m1["id"] {
		t.Fatalf("repeat client_message_id: %d %v", code, again)
	}
	if code, m := send("a", id, map[string]any{"type": "text", "text": "  "}); code != 422 {
		t.Errorf("empty text: %d %v", code, m)
	}
	if code, m := send("a", id, map[string]any{"type": "text", "text": string(make([]rune, 4001))}); code != 422 {
		t.Errorf("long text: %d %v", code, m)
	}
	if code, m := send("a", id, map[string]any{"type": "lab_result", "lab_result_id": "00000000-0000-0000-0000-000000000009"}); code != 422 {
		t.Errorf("a lab result that is not theirs: %d %v", code, m)
	}
	if code, m := send("a", id, map[string]any{"type": "image", "attachment": map[string]any{"file_id": "00000000-0000-0000-0000-000000000009"}}); code != 422 {
		t.Errorf("an unknown file: %d %v", code, m)
	}
	if _, list := api("GET", "/api/v1/conversations?unread=true", "doc", nil); len(list["conversations"].([]any)) != 1 {
		t.Fatalf("doctor's unread list: %v", list)
	} else if c := list["conversations"].([]any)[0].(map[string]any); c["unread_count"] != float64(1) || c["patient"].(map[string]any)["parent_name"] != "Ibu Uji" || c["patient"].(map[string]any)["child_name"] != "Salsabila Nur" || c["patient"].(map[string]any)["user_id"] != userA ||
		c["last_message"].(map[string]any)["preview"] != "Anak saya demam sejak semalam" {
		t.Errorf("staff item: %v", c)
	}
	if _, list := api("GET", "/api/v1/conversations", "doc2", nil); len(list["conversations"].([]any)) != 0 {
		t.Errorf("another doctor sees none: %v", list)
	}
	if _, list := api("GET", "/api/v1/conversations", "admin", nil); len(list["conversations"].([]any)) != 1 {
		t.Errorf("the facility admin sees the facility's: %v", list)
	}
	if _, list := api("GET", "/api/v1/conversations", "outsider", nil); len(list["conversations"].([]any)) != 0 {
		t.Errorf("another facility sees none: %v", list)
	}
	for _, tok := range []string{"b", "doc2", "outsider"} {
		if code, m := api("GET", "/api/v1/conversations/"+id, tok, nil); code != 404 || errCode(m) != "conversation_not_found" {
			t.Errorf("%s reads: %d %v", tok, code, m)
		}
		if code, _ := send(tok, id, map[string]any{"type": "text", "text": "hai"}); code != 404 {
			t.Errorf("%s sends: %d", tok, code)
		}
		if code, _ := api("POST", "/api/v1/conversations/"+id+"/read", tok, nil); code != 404 {
			t.Errorf("%s marks read: %d", tok, code)
		}
	}
	if code, m := api("GET", "/api/v1/conversations/"+id+"/messages", "doc", nil); code != 200 || m["unread_count"] != float64(1) {
		t.Fatalf("doctor reads: %d %v", code, m)
	}
	if got := one(`SELECT count(*)::text FROM audit_logs WHERE action = 'conversation.view' AND resource_id = $1 AND actor_id = $2`, id, docUser); got == "0" {
		t.Error("a doctor reading the chat is audited")
	}
	if code, r := api("POST", "/api/v1/conversations/"+id+"/read", "doc", nil); code != 200 || r["read_count"] != float64(1) || r["unread_count"] != float64(0) {
		t.Fatalf("read: %d %v", code, r)
	}
	if _, r := api("POST", "/api/v1/conversations/"+id+"/read", "doc", nil); r["read_count"] != float64(0) {
		t.Errorf("read_at is set once: %v", r)
	}
	if _, m := api("GET", "/api/v1/conversations/"+id+"/messages", "a", nil); m["messages"].([]any)[0].(map[string]any)["read_at"] == nil {
		t.Errorf("the parent sees the doctor read it: %v", m)
	}
	if code, r := send("doc", id, map[string]any{"type": "text", "text": "Silakan bawa ke klinik hari ini."}); code != 201 || r["mine"] != true || r["sender"].(map[string]any)["role"] != "doctor" {
		t.Fatalf("doctor replies: %d %v", code, r)
	}
	if _, c := api("GET", "/api/v1/conversations/"+id, "a", nil); c["unread_count"] != float64(1) {
		t.Errorf("parent unread: %v", c)
	}
	if code, _ := send("doc", id, map[string]any{"type": "lab_result", "lab_result_id": "00000000-0000-0000-0000-000000000009"}); code != 422 {
		t.Errorf("a doctor cannot share a lab result: %d", code)
	}

	// An attachment: the recipient reads it through the files module, a stranger does not.
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	upload := func(userID string) string {
		who := authctx.Principal{UserID: userID}
		sum := sha256.Sum256(png)
		d, err := filesSvc.Declare(ctx, who, filesservice.DeclareInput{Purpose: "chat_attachment", FileName: "ruam.png", ContentType: "image/png", SizeBytes: int64(len(png)), SHA256: hex.EncodeToString(sum[:])})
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
	file := upload(userA)
	code, im := send("a", id, map[string]any{"type": "image", "attachment": map[string]any{"file_id": file, "caption": "Ruam di perut"}})
	if code != 201 {
		t.Fatalf("image: %d %v", code, im)
	}
	if a, _ := im["attachment"].(map[string]any); a["kind"] != "image" || a["caption"] != "Ruam di perut" || a["download_path"] != "/api/v1/files/"+file {
		t.Errorf("attachment: %v", im["attachment"])
	}
	if code, m := send("a", id, map[string]any{"type": "image", "attachment": map[string]any{"file_id": file}}); code != 422 {
		t.Errorf("a file can be sent once: %d %v", code, m)
	}
	if _, err := filesSvc.Get(ctx, principals["doc"], file, "inline"); err != nil {
		t.Errorf("the doctor reads the photo: %v", err)
	}
	for _, tok := range []string{"b", "doc2", "outsider"} {
		if _, err := filesSvc.Get(ctx, principals[tok], file, "inline"); !errors.Is(err, filesdomain.ErrNotFound) {
			t.Errorf("%s reads the photo: %v", tok, err)
		}
	}

	// Archive: no new messages until it is reopened. Either side may.
	if code, c := api("PATCH", "/api/v1/conversations/"+id, "doc", map[string]any{"status": "archived"}); code != 200 || c["status"] != "archived" || c["can_send"] != false {
		t.Fatalf("archive: %d %v", code, c)
	}
	if code, m := send("a", id, map[string]any{"type": "text", "text": "halo"}); code != 409 || errCode(m) != "conversation_archived" {
		t.Errorf("send to archived: %d %v", code, m)
	}
	if code, _ := api("PATCH", "/api/v1/conversations/"+id, "a", map[string]any{"status": "bogus"}); code != 422 {
		t.Errorf("bad status: %d", code)
	}
	if code, c := api("PATCH", "/api/v1/conversations/"+id, "a", map[string]any{"status": "open"}); code != 200 || c["can_send"] != true {
		t.Fatalf("reopen: %d %v", code, c)
	}

	// Rate limit: the second message in a burst of one is refused.
	if code, _ := do(limited, "POST", "/api/v1/conversations/"+id+"/messages", "a", map[string]any{"type": "text", "text": "satu"}); code != 201 {
		t.Fatalf("first: %d", code)
	}
	if code, m := do(limited, "POST", "/api/v1/conversations/"+id+"/messages", "a", map[string]any{"type": "text", "text": "dua"}); code != 429 || errCode(m) != "rate_limited" {
		t.Errorf("second: %d %v", code, m)
	}

	// 1000 messages, paged both ways: every message once, in order.
	exec(`INSERT INTO messages (conversation_id, sender_user_id, sender_role, type, body, created_at)
		SELECT $1, $2, 'patient', 'text', 'pesan ' || g, now() + (g || ' seconds')::interval FROM generate_series(1, 1000) g`, id, userA)
	var total int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE conversation_id = $1`, id).Scan(&total); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var newest []string
	path := "/api/v1/conversations/" + id + "/messages?limit=100"
	for pages := 0; ; pages++ {
		if pages > total {
			t.Fatal("paging does not end")
		}
		code, pg := api("GET", path, "a", nil)
		if code != 200 {
			t.Fatalf("page: %d %v", code, pg)
		}
		msgs := pg["messages"].([]any)
		for i := len(msgs) - 1; i >= 0; i-- { // each page is ascending; pages walk back in time
			mid := msgs[i].(map[string]any)["id"].(string)
			if seen[mid] {
				t.Fatalf("message %s twice", mid)
			}
			seen[mid] = true
		}
		if newest == nil {
			for _, x := range msgs {
				newest = append(newest, x.(map[string]any)["text"].(string))
			}
		}
		next, _ := pg["next_cursor"].(string)
		if next == "" {
			break
		}
		path = "/api/v1/conversations/" + id + "/messages?limit=100&before=" + next
	}
	if len(seen) != total {
		t.Errorf("paged %d of %d", len(seen), total)
	}
	if len(newest) != 100 || newest[99] != "pesan 1000" {
		t.Errorf("the newest page ends with the newest message: %v", newest[len(newest)-1])
	}
	// after=: everything newer than a message, ascending.
	_, first := api("GET", "/api/v1/conversations/"+id+"/messages?limit=1", "a", nil)
	_, firstPage := api("GET", "/api/v1/conversations/"+id+"/messages?limit=100&before="+first["next_cursor"].(string), "a", nil)
	anchor := firstPage["messages"].([]any)[0].(map[string]any)["id"].(string)
	code, fwd := api("GET", "/api/v1/conversations/"+id+"/messages?limit=100&after="+anchor, "a", nil)
	if code != 200 || len(fwd["messages"].([]any)) != 100 {
		t.Fatalf("after: %d %v", code, fwd)
	}
	if code, m := api("GET", "/api/v1/conversations/"+id+"/messages?before=zzz", "a", nil); code != 422 {
		t.Errorf("bad cursor: %d %v", code, m)
	}
	if code, _ := api("GET", "/api/v1/conversations/"+id+"/messages?limit=101", "a", nil); code != 422 {
		t.Errorf("limit: %d", code)
	}
	if code, _ := api("GET", "/api/v1/conversations?q=Salsa", "a", nil); code != 200 {
		t.Errorf("search: %d", code)
	}
	_, list := api("GET", "/api/v1/conversations?limit=1", "a", nil)
	if len(list["conversations"].([]any)) != 1 {
		t.Errorf("patient list: %v", list)
	}
}
