package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	chathttp "github.com/sangmul/medikmu-backend/internal/chat/http"
	chatservice "github.com/sangmul/medikmu-backend/internal/chat/service"
	chatstore "github.com/sangmul/medikmu-backend/internal/chat/store"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	directorystore "github.com/sangmul/medikmu-backend/internal/directory/store"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	notificationsdomain "github.com/sangmul/medikmu-backend/internal/notifications/domain"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	notificationsstore "github.com/sangmul/medikmu-backend/internal/notifications/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	realtimehttp "github.com/sangmul/medikmu-backend/internal/realtime/http"
	realtimeservice "github.com/sangmul/medikmu-backend/internal/realtime/service"
)

// TestRealtimeEndToEnd: a parent and a doctor exchange a message (sent over REST, delivered over the sockets), a third user
// connected at the same time hears nothing, and booking and notification events reach only their owner.
func TestRealtimeEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	hub := realtimeservice.NewHub()
	stack.bookingEvents.hub = hub
	dirSvc := directoryservice.New(directorystore.New(pool), directorySlots{stack.schedule})
	familySvc := familyservice.New(familystore.New(pool))
	stack.bookingDir.dir = dirSvc
	stack.bookingFamily.svc = familySvc
	chatSvc := chatservice.New(chatstore.New(pool), chatDoctors{dirSvc}, chatMembers{familySvc}, chatBookings{stack.appointments, dirSvc}, au, chatservice.WithEvents(chatEvents{hub}))
	notifSvc := notificationsservice.New(notificationsstore.New(pool), notificationsservice.WithEvents(notificationEvents{hub}))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httptest.NewServer(httpx.NewRouter(config.Config{},
		chathttp.New(chatSvc, verify).Mount,
		realtimehttp.New(hub, realtimeservice.NewTickets(nil, 0), realtimeChat{chatSvc}, verify).Mount))
	defer srv.Close()

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat', 'clinic', 'Jl. A', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`)
	docUser := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('doc@x.test', 'x', 'dr. Anindya') RETURNING id::text`)
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docUser, fac); err != nil {
		t.Fatal(err)
	}
	principals["doc"] = authctx.Principal{UserID: docUser, FacilityID: fac, Role: "doctor"}
	prof := one(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, bookable, listed_publicly) VALUES ($1, $2, 'pediatrics', true, true) RETURNING id::text`, fac, docUser)
	n := 0
	parent := func(token string) (user, member string) {
		n++
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Ibu Uji') RETURNING id::text`, fmt.Sprintf("p%d@x.test", n))
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-07-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := parent("a")
	userC, _ := parent("c") // a third user, connected, in no conversation with anybody
	booking := one(`INSERT INTO appointments (facility_id, doctor_user_id, requested_patient, booked_by_user_id, family_member_id, starts_at, minutes, status, source)
		VALUES ($1, $2, '{"full_name":"x"}', $3, $4, now() + interval '48 hours', 30, 'booked', 'booking') RETURNING id::text`, fac, docUser, userA, memA)

	api := func(method, path, token string, body any) (int, map[string]any) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var m map[string]any
		_ = json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m
	}
	code, conv := api("POST", "/api/v1/conversations", "a", map[string]any{"doctor_id": prof, "family_member_id": memA})
	if code != 201 {
		t.Fatalf("start: %d %v", code, conv)
	}
	convID := conv["id"].(string)

	// Sockets: the parent with a ticket (as a browser would), the doctor and the third user with Bearer.
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"
	_, tk := api("POST", "/api/v1/ws/tickets", "a", map[string]any{})
	connect := func(url, token string) *websocket.Conn {
		opts := &websocket.DialOptions{}
		if token != "" {
			opts.HTTPHeader = http.Header{"Authorization": {"Bearer " + token}}
		}
		c, resp, err := websocket.Dial(dctx, url, opts)
		if resp != nil && err != nil { // after a successful upgrade the body is the socket itself
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		return c
	}
	pc, dc, cc := connect(wsURL+"?ticket="+tk["ticket"].(string), ""), connect(wsURL, "doc"), connect(wsURL, "c")
	frames := map[*websocket.Conn]chan map[string]any{}
	for _, c := range []*websocket.Conn{pc, dc, cc} {
		ch := make(chan map[string]any, 64)
		frames[c] = ch
		go func(c *websocket.Conn) {
			for {
				_, b, err := c.Read(dctx)
				if err != nil {
					return
				}
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				ch <- m
			}
		}(c)
	}
	wait := func(c *websocket.Conn, typ string) map[string]any {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case m := <-frames[c]:
				if m["type"] == typ {
					return m["data"].(map[string]any)
				}
			case <-deadline:
				t.Fatalf("no %s frame", typ)
			}
		}
	}

	// The parent sends over REST; the doctor hears it with their unread count, the parent's other devices too.
	code, msg := api("POST", "/api/v1/conversations/"+convID+"/messages", "a", map[string]any{"type": "text", "text": "Anak saya demam", "client_message_id": "11111111-1111-4111-8111-111111111111"})
	if code != 201 {
		t.Fatalf("send: %d %v", code, msg)
	}
	got := wait(dc, "message.new")
	if got["id"] != msg["id"] || got["conversation_id"] != convID || got["unread_count"] != float64(1) || got["text"] != "Anak saya demam" || got["mine"] != false {
		t.Errorf("doctor's message.new: %v", got)
	}
	if own := wait(pc, "message.new"); own["mine"] != true || own["unread_count"] != float64(0) {
		t.Errorf("parent's own copy: %v", own)
	}

	// The doctor reads over the socket (same effect as POST /read): the parent gets the receipt, the database has read_at.
	rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
	defer rcancel()
	if err := dc.Write(rctx, websocket.MessageText, []byte(fmt.Sprintf(`{"v":1,"type":"read","data":{"conversation_id":%q,"up_to_message_id":%q}}`, convID, msg["id"]))); err != nil {
		t.Fatal(err)
	}
	if r := wait(pc, "message.read"); r["conversation_id"] != convID || r["reader_user_id"] != docUser || r["up_to_message_id"] != msg["id"] || r["read_at"] == nil {
		t.Errorf("message.read: %v", r)
	}
	if one(`SELECT (read_at IS NOT NULL)::text FROM messages WHERE id = $1`, msg["id"]) != "true" {
		t.Error("the read frame marks the message read")
	}
	// Typing goes to the counterpart only.
	if err := dc.Write(rctx, websocket.MessageText, []byte(fmt.Sprintf(`{"v":1,"type":"typing","data":{"conversation_id":%q,"typing":true}}`, convID))); err != nil {
		t.Fatal(err)
	}
	if ty := wait(pc, "typing"); ty["user_id"] != docUser || ty["typing"] != true {
		t.Errorf("typing: %v", ty)
	}
	// A third user typing into someone else's conversation is refused and heard by nobody.
	if err := cc.Write(rctx, websocket.MessageText, []byte(fmt.Sprintf(`{"v":1,"type":"typing","data":{"conversation_id":%q,"typing":true}}`, convID))); err != nil {
		t.Fatal(err)
	}
	if e := wait(cc, "error"); e["code"] != "conversation_not_found" {
		t.Errorf("third user typing: %v", e)
	}

	// Booking and notification events go to the booking's account only.
	if _, err := stack.appointments.CancelBooking(ctx, principals["a"], booking, ""); err != nil {
		t.Fatalf("cancel booking: %v", err)
	}
	if b := wait(pc, "booking.updated"); b["booking_id"] != booking || b["status"] != "cancelled" {
		t.Errorf("booking.updated: %v", b)
	}
	if err := notifSvc.Notify(ctx, notificationsdomain.Event{UserID: userA, Kind: notificationsdomain.KindChat, FamilyMemberID: memA, TargetType: "conversation", TargetID: convID,
		Data: map[string]any{"conversation_id": convID}}); err != nil {
		t.Fatal(err)
	}
	nt := wait(pc, "notification.created")
	if nt["id"] == nil || nt["category"] != "chat" || nt["title"] == "" || len(nt) != 3 {
		t.Errorf("notification.created carries an id, a category and a title only: %v", nt)
	}

	// The third user saw none of it: only their hello and the error to their own bad frame.
	time.Sleep(100 * time.Millisecond)
	for {
		select {
		case m := <-frames[cc]:
			if typ := m["type"]; typ != "hello" && typ != "error" {
				t.Errorf("the third user received %v", m)
			}
			continue
		default:
		}
		break
	}
	_ = userC
	if code, _ := api("POST", "/api/v1/ws/tickets", "bad", map[string]any{}); code != 401 {
		t.Errorf("ticket without a session: %d", code)
	}
}
