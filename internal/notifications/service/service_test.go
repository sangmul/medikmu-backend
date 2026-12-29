package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/notifications/notifytest"
	"github.com/sangmul/medikmu-backend/internal/notifications/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
	"github.com/sangmul/medikmu-backend/internal/platform/push"
)

const (
	alice = "a0000000-0000-4000-8000-000000000001"
	bob   = "a0000000-0000-4000-8000-000000000002"
	fac   = "b0000000-0000-4000-8000-000000000001"
	other = "b0000000-0000-4000-8000-000000000002"
	child = "c0000000-0000-4000-8000-000000000001"
)

var epoch = time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC) // 10:00 in Jakarta

type env struct {
	svc   *service.Service
	store *notifytest.MemStore
	push  *push.Memory
	mail  *mailer.Memory
	now   time.Time
}

type names struct{}

func (names) PatientName(_ context.Context, _, id string) (string, bool) {
	return map[string]string{"p1": "Rendra Wijaya"}[id], id == "p1"
}
func (names) FamilyMemberName(_ context.Context, userID, id string) (string, bool) {
	if userID == alice && id == child {
		return "Salsabila", true
	}
	return "", false
}

type family struct{}

func (family) CheckMember(_ context.Context, userID, id string) error {
	if userID == alice && id == child {
		return nil
	}
	return domain.ErrFamilyMemberNotFound
}

func newEnv(opts ...service.Option) *env {
	e := &env{store: notifytest.NewMemStore(), push: &push.Memory{Errs: map[string]error{}}, mail: &mailer.Memory{}, now: epoch}
	e.store.Clock = func() time.Time { return e.now }
	all := append([]service.Option{service.WithPush(e.push), service.WithMailer(e.mail), service.WithResolver(names{}), service.WithFamily(family{}),
		service.WithClock(func() time.Time { return e.now }), service.WithBackoff()}, opts...)
	e.svc = service.New(e.store, all...)
	e.store.SetMember(alice, fac, true)
	e.store.SetEmail(alice, "alice@example.com")
	return e
}

func staff(user string) authctx.Principal {
	return authctx.Principal{UserID: user, FacilityID: fac, Role: "doctor"}
}
func personal(user string) authctx.Principal { return authctx.Principal{UserID: user} }

func (e *env) device(t *testing.T, user, token, tz string) {
	t.Helper()
	if _, _, err := e.svc.RegisterDevice(context.Background(), personal(user), service.DeviceInput{Platform: "android", Token: token, DeviceID: "dev-" + token, Timezone: tz}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) notify(t *testing.T, ev domain.Event) {
	t.Helper()
	if err := e.svc.Notify(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
}

func (e *env) deliver(n domain.Notification) { e.svc.Deliver(context.Background(), n) }

func note(kind string, extra ...func(*domain.Notification)) domain.Notification {
	n := domain.Notification{ID: "n1", UserID: alice, FacilityID: fac, Kind: kind}
	for _, f := range extra {
		f(&n)
	}
	return n
}

func patientNote(kind string) domain.Notification {
	return domain.Notification{ID: "n2", UserID: alice, Kind: kind}
}

func TestNotify_ValidatesAndDedupes(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	bad := []domain.Event{
		{UserID: "x", FacilityID: fac, Kind: domain.KindMessage},
		{UserID: alice, FacilityID: fac, Kind: "lab"}, // patient kind for a facility
		{UserID: alice, Kind: domain.KindAbnormalLab}, // staff kind without a facility
		{UserID: alice, FacilityID: fac, Kind: domain.KindMessage, Data: map[string]any{"name": []string{"x"}}},
		{UserID: alice, Kind: domain.KindLab, TargetType: "invoice"},
	}
	for i, ev := range bad {
		var ve *domain.ValidationError
		if err := e.svc.Notify(ctx, ev); !errors.As(err, &ve) {
			t.Errorf("event %d: want validation error, got %v", i, err)
		}
	}

	// "3 appointment requests" is one row updated in place, and unread again.
	ev := domain.Event{UserID: alice, FacilityID: fac, Kind: domain.KindAppointmentRequest, DedupeKey: "appt", Data: map[string]any{"count": 1}}
	e.notify(t, ev)
	if _, _, err := e.svc.MarkRead(ctx, staff(alice), nil, true); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Minute)
	ev.Data = map[string]any{"count": 3}
	e.notify(t, ev)
	page, err := e.svc.List(ctx, staff(alice), service.Query{})
	if err != nil || len(page.Staff) != 1 {
		t.Fatalf("one row expected: %v %+v", err, page)
	}
	if it := page.Staff[0]; it.Title != "3 permintaan janji temu" || it.Read || page.UnreadCount != 1 {
		t.Fatalf("updated in place and unread again: %+v unread=%d", it, page.UnreadCount)
	}
}

func TestList_RenderedByContext(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.notify(t, domain.Event{UserID: alice, FacilityID: fac, Kind: domain.KindAbnormalLab, Data: map[string]any{"patient_id": "p1", "resource_type": "lab_result", "resource_id": "r1"}})
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindLab, FamilyMemberID: child, TargetType: "lab_result", TargetID: "r1"})

	sp, _ := e.svc.List(ctx, staff(alice), service.Query{})
	if len(sp.Staff) != 1 || len(sp.Patient) != 0 {
		t.Fatalf("facility context shows only facility notifications: %+v", sp)
	}
	it := sp.Staff[0]
	if it.Title != "Hasil lab abnormal" || it.Detail != "Rendra Wijaya" || it.LinkPath != "/lab-results" || it.ResourceType != "lab_result" || it.ResourceID != "r1" {
		t.Fatalf("staff item: %+v", it)
	}
	pp, _ := e.svc.List(ctx, personal(alice), service.Query{})
	if len(pp.Patient) != 1 || len(pp.Staff) != 0 {
		t.Fatalf("personal context shows only patient notifications: %+v", pp)
	}
	if p := pp.Patient[0]; p.Category != "lab" || p.Title != "Hasil lab sudah tersedia" || p.Body != "Untuk Salsabila" || p.TargetType != "lab_result" {
		t.Fatalf("patient item: %+v", p)
	}
	// Names are resolved at read time and absent when unknown, never stored.
	for _, n := range e.storeNotes(t) {
		for _, v := range n.Data {
			if s, _ := v.(string); strings.Contains(s, "Rendra") || strings.Contains(s, "Salsabila") {
				t.Fatalf("a name was stored: %+v", n)
			}
		}
	}
	if _, err := e.svc.List(ctx, staff(alice), service.Query{Category: "lab"}); err == nil {
		t.Fatal("category is a personal-context filter")
	}
	if _, err := e.svc.List(ctx, staff(alice), service.Query{Limit: 101}); err == nil {
		t.Fatal("limit over 100 must be rejected")
	}
}

func (e *env) storeNotes(t *testing.T) []domain.Notification {
	t.Helper()
	var all []domain.Notification
	for _, sc := range []domain.Scope{{UserID: alice, FacilityID: fac}, {UserID: alice}} {
		rows, _ := e.store.List(context.Background(), sc, domain.ListFilter{Since: epoch.Add(-time.Hour)}, nil, 100)
		all = append(all, rows...)
	}
	return all
}

func TestIsolation_UserFacilityAndRemovedMember(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.store.SetMember(bob, fac, true)
	e.notify(t, domain.Event{UserID: alice, FacilityID: fac, Kind: domain.KindMessage})
	e.notify(t, domain.Event{UserID: alice, FacilityID: other, Kind: domain.KindMessage})
	e.store.SetMember(alice, other, true)

	if p, _ := e.svc.List(ctx, staff(bob), service.Query{}); len(p.Staff) != 0 {
		t.Fatalf("bob must not see alice's notifications: %+v", p)
	}
	own, _ := e.svc.List(ctx, staff(alice), service.Query{})
	if len(own.Staff) != 1 {
		t.Fatalf("only the active facility's notifications: %+v", own)
	}
	// Bob cannot mark alice's notification read.
	if n, _, err := e.svc.MarkRead(ctx, staff(bob), []string{own.Staff[0].ID}, false); err != nil || n != 0 {
		t.Fatalf("bob marked alice's notification: n=%d err=%v", n, err)
	}
	if p, _ := e.svc.List(ctx, staff(alice), service.Query{UnreadOnly: true}); len(p.Staff) != 1 {
		t.Fatal("alice's notification must still be unread")
	}
	// A user removed from a facility stops seeing its notifications, even with a still-valid token.
	e.store.SetMember(alice, fac, false)
	if p, _ := e.svc.List(ctx, staff(alice), service.Query{}); len(p.Staff) != 0 || p.UnreadCount != 0 {
		t.Fatalf("removed member still sees notifications: %+v", p)
	}
}

func TestMarkRead(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.notify(t, domain.Event{UserID: alice, FacilityID: fac, Kind: domain.KindMessage})
	e.notify(t, domain.Event{UserID: alice, FacilityID: fac, Kind: domain.KindDocument})
	page, _ := e.svc.List(ctx, staff(alice), service.Query{})
	id := page.Staff[0].ID

	for i := 0; i < 2; i++ { // idempotent
		updated, unread, err := e.svc.MarkRead(ctx, staff(alice), []string{id}, false)
		if err != nil || unread != 1 || updated != 1-i {
			t.Fatalf("round %d: updated=%d unread=%d err=%v", i, updated, unread, err)
		}
	}
	if updated, unread, _ := e.svc.MarkRead(ctx, staff(alice), nil, true); updated != 1 || unread != 0 {
		t.Fatalf("all: updated=%d unread=%d", updated, unread)
	}
	for name, c := range map[string]struct {
		ids []string
		all bool
	}{"neither": {}, "both": {[]string{id}, true}, "bad id": {[]string{"nope"}, false}, "too many": {make([]string, 101), false}} {
		var ve *domain.ValidationError
		if _, _, err := e.svc.MarkRead(ctx, staff(alice), c.ids, c.all); !errors.As(err, &ve) {
			t.Errorf("%s: want validation error, got %v", name, err)
		}
	}
}

func TestMarkRead_ConcurrentUnreadCountStaysCorrect(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		e.notify(t, domain.Event{UserID: alice, Kind: domain.KindSystem, DedupeKey: fmt.Sprint(i)})
	}
	page, _ := e.svc.List(ctx, personal(alice), service.Query{Limit: 100})
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ids []string
			for _, p := range page.Patient {
				ids = append(ids, p.ID)
			}
			n, _, _ := e.svc.MarkRead(ctx, personal(alice), ids, false)
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != 20 {
		t.Fatalf("each notification changes exactly once across concurrent calls, got %d", total)
	}
	if p, _ := e.svc.List(ctx, personal(alice), service.Query{}); p.UnreadCount != 0 {
		t.Fatalf("unread: %d", p.UnreadCount)
	}
}

func TestRetention(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindSystem, DedupeKey: "old"})
	e.now = e.now.Add(domain.Retention + time.Hour)
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindSystem, DedupeKey: "new"})
	if p, _ := e.svc.List(ctx, personal(alice), service.Query{}); len(p.Patient) != 1 || p.UnreadCount != 1 {
		t.Fatalf("expired entries are not listed: %+v", p)
	}
	if n, err := e.svc.Purge(ctx); err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
}

func TestStaffPreferencesGateDelivery(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.device(t, alice, "tok-1", "")

	// Defaults: appointment requests are pushed and e-mailed.
	e.deliver(note(domain.KindAppointmentRequest))
	if len(e.push.Messages()) != 1 || len(e.mail.Sent) != 1 || e.mail.Sent[0].To != "alice@example.com" {
		t.Fatalf("defaults: push=%d mail=%d", len(e.push.Messages()), len(e.mail.Sent))
	}
	// Switched off: nothing is sent for it, but other kinds still are.
	if _, err := e.svc.SaveStaffPreferences(ctx, staff(alice), domain.StaffPrefs{Messages: true}); err != nil {
		t.Fatal(err)
	}
	e.deliver(note(domain.KindAppointmentRequest))
	e.deliver(note(domain.KindAbnormalLab))
	if len(e.push.Messages()) != 1 || len(e.mail.Sent) != 1 {
		t.Fatalf("preferences must be honoured: push=%d mail=%d", len(e.push.Messages()), len(e.mail.Sent))
	}
	e.deliver(note(domain.KindMessage))
	if len(e.push.Messages()) != 2 {
		t.Fatal("messages are on")
	}
	// Security alerts are always on.
	e.deliver(note(domain.KindSecurityAlert))
	if len(e.push.Messages()) != 3 || len(e.mail.Sent) != 2 {
		t.Fatalf("security alerts are not configurable: push=%d mail=%d", len(e.push.Messages()), len(e.mail.Sent))
	}
}

func TestPatientPreferencesAndQuietHours(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.device(t, alice, "tok-jkt", "Asia/Jakarta") // 10:00 now
	e.deliver(patientNote(domain.KindLab))
	if len(e.push.Messages()) != 1 {
		t.Fatal("default preferences push")
	}

	p := domain.DefaultPatientPrefs()
	p.Categories[domain.KindLab] = domain.CategoryPref{Push: false}
	if _, err := e.svc.SavePatientPreferences(ctx, personal(alice), p); err != nil {
		t.Fatal(err)
	}
	e.deliver(patientNote(domain.KindLab))
	e.deliver(patientNote(domain.KindVisit))
	if got := len(e.push.Messages()); got != 2 {
		t.Fatalf("lab is off, visit is on: %d", got)
	}

	// Quiet hours use the device's timezone: 03:00 UTC is 10:00 in Jakarta but 22:00 the day before in New York.
	e.device(t, alice, "tok-ny", "America/New_York")
	p.QuietFrom, p.QuietTo = "21:00", "07:00"
	if _, err := e.svc.SavePatientPreferences(ctx, personal(alice), p); err != nil {
		t.Fatal(err)
	}
	before := len(e.push.Messages())
	e.deliver(patientNote(domain.KindVisit))
	msgs := e.push.Messages()[before:]
	if len(msgs) != 1 || msgs[0].Token != "tok-jkt" {
		t.Fatalf("only the device outside quiet hours is pushed: %+v", msgs)
	}
	// System notifications ignore quiet hours.
	before = len(e.push.Messages())
	e.deliver(patientNote(domain.KindSystem))
	if got := len(e.push.Messages()) - before; got != 2 {
		t.Fatalf("system pushes to every device: %d", got)
	}
	// Patient e-mail is opt-in.
	e.deliver(patientNote(domain.KindVisit))
	if len(e.mail.Sent) != 0 {
		t.Fatal("e-mail is off by default for patients")
	}
	p.Email = true
	_, _ = e.svc.SavePatientPreferences(ctx, personal(alice), p)
	e.deliver(patientNote(domain.KindVisit))
	if len(e.mail.Sent) != 1 {
		t.Fatalf("e-mail on: %d", len(e.mail.Sent))
	}
}

func TestPushPayloadsCarryNoPII(t *testing.T) {
	e := newEnv()
	e.device(t, alice, "tok-1", "")
	kinds := []domain.Notification{
		note(domain.KindAbnormalLab, func(n *domain.Notification) {
			n.Data = map[string]any{"patient_id": "p1", "resource_id": "lab-secret", "patient_name": "Rendra Wijaya", "result": "Hb 6.1 g/dL"}
		}),
		note(domain.KindMessage, func(n *domain.Notification) { n.Data = map[string]any{"patient_id": "p1", "preview": "demam berdarah"} }),
		note(domain.KindSecurityAlert, func(n *domain.Notification) { n.Data = map[string]any{"reason": "sign_in_blocked", "city": "Surabaya"} }),
		patientNote(domain.KindLab),
	}
	kinds[3].FamilyMemberID = child
	kinds[3].TargetID = "r1"
	kinds[3].Data = map[string]any{"result": "Hb 6.1 g/dL", "diagnosis": "anemia"}
	for _, n := range kinds {
		e.deliver(n)
	}
	for _, m := range e.push.Messages() {
		blob := fmt.Sprint(m)
		for _, banned := range []string{"Rendra", "Wijaya", "Hb 6.1", "demam", "Surabaya", "anemia", "lab-secret", "Salsabila"} {
			if strings.Contains(blob, banned) {
				t.Errorf("push payload leaks %q: %s", banned, blob)
			}
		}
		if len(m.Data) != 2 || m.Data["kind"] == "" || m.Data["notification_id"] == "" {
			t.Errorf("push data must be kind and notification id only: %v", m.Data)
		}
	}
	for _, mm := range e.mail.Sent {
		if strings.Contains(mm.Subject+mm.Body, "Rendra") || strings.Contains(mm.Subject+mm.Body, "Hb 6.1") {
			t.Errorf("e-mail leaks data: %+v", mm)
		}
	}
	if got := service.PushMessage(patientNote(domain.KindLab), "t").Title; got != "Hasil lab sudah tersedia" {
		t.Fatalf("static title: %q", got)
	}
}

func TestDelivery_RetriesAndDropsRejectedTokens(t *testing.T) {
	e := newEnv()
	e.device(t, alice, "tok-gone", "")
	e.device(t, alice, "tok-ok", "")
	e.push.Errs["tok-gone"] = push.ErrUnregistered
	e.deliver(patientNote(domain.KindVisit))
	devs, _ := e.store.Devices(context.Background(), alice)
	if len(devs) != 1 || devs[0].Token != "tok-ok" {
		t.Fatalf("a token the provider rejected must be removed: %+v", devs)
	}
	if len(e.push.Messages()) != 1 {
		t.Fatal("the other device still gets the push")
	}

	flaky := &flakyPush{failures: 2}
	e2 := newEnv(service.WithPush(flaky), service.WithBackoff(0, 0))
	e2.device(t, alice, "tok-1", "")
	e2.deliver(patientNote(domain.KindVisit))
	if flaky.calls != 3 || flaky.ok != 1 {
		t.Fatalf("transient errors are retried with backoff: calls=%d ok=%d", flaky.calls, flaky.ok)
	}
}

type flakyPush struct{ failures, calls, ok int }

func (f *flakyPush) Send(context.Context, push.Message) error {
	f.calls++
	if f.calls <= f.failures {
		return errors.New("temporary")
	}
	f.ok++
	return nil
}

func TestRunDeliversQueuedNotifications(t *testing.T) {
	e := newEnv()
	e.device(t, alice, "tok-1", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.svc.Run(ctx, 1); close(done) }()
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindVisit})
	deadline := time.Now().Add(2 * time.Second)
	for len(e.push.Messages()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if len(e.push.Messages()) != 1 {
		t.Fatal("queued notification was not delivered")
	}
}

func TestPatientPreferencesValidation(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	mutate := func(f func(*domain.PatientPrefs)) error {
		p := domain.DefaultPatientPrefs()
		f(&p)
		_, err := e.svc.SavePatientPreferences(ctx, personal(alice), p)
		return err
	}
	tests := map[string]struct {
		f     func(*domain.PatientPrefs)
		field string
		code  string
	}{
		"system cannot be disabled": {func(p *domain.PatientPrefs) { p.Categories["system"] = domain.CategoryPref{} }, "categories.system.push", "category_required"},
		"bad quiet from":            {func(p *domain.PatientPrefs) { p.QuietFrom = "25:00" }, "quiet_hours.from", ""},
		"bad quiet to":              {func(p *domain.PatientPrefs) { p.QuietTo = "6am" }, "quiet_hours.to", ""},
		"lead minutes too big": {func(p *domain.PatientPrefs) {
			p.Categories["medicine"] = domain.CategoryPref{Push: true, LeadMinutes: 121}
		}, "categories.medicine.lead_minutes", ""},
		"lead minutes only medicine": {func(p *domain.PatientPrefs) { p.Categories["lab"] = domain.CategoryPref{Push: true, LeadMinutes: 5} }, "categories.lab.lead_minutes", ""},
		"missing category":           {func(p *domain.PatientPrefs) { delete(p.Categories, "kia") }, "categories.kia", ""},
		"unknown category":           {func(p *domain.PatientPrefs) { p.Categories["spam"] = domain.CategoryPref{Push: true} }, "categories.spam", ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var ve *domain.ValidationError
			err := mutate(tt.f)
			if !errors.As(err, &ve) || ve.Fields[tt.field] == "" || ve.Code != tt.code {
				t.Fatalf("want %q error on %q, got %v", tt.code, tt.field, err)
			}
		})
	}
	if err := mutate(func(p *domain.PatientPrefs) {
		p.Categories["medicine"] = domain.CategoryPref{Push: true, LeadMinutes: 15}
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.svc.PatientPreferences(ctx, personal(alice))
	if got.Categories["medicine"].LeadMinutes != 15 {
		t.Fatalf("saved: %+v", got)
	}
	// Contexts do not mix.
	if _, err := e.svc.PatientPreferences(ctx, staff(alice)); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff context: %v", err)
	}
	if _, err := e.svc.StaffPreferences(ctx, personal(alice)); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("personal context: %v", err)
	}
	if def, _ := e.svc.StaffPreferences(ctx, staff(bob)); !def.AppointmentRequests || !def.AbnormalLabs || !def.Messages || def.DailySummary {
		t.Fatalf("staff defaults: %+v", def)
	}
}

func TestDevices(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	in := service.DeviceInput{Platform: "android", Token: "tok-A", DeviceID: "dev-1", DeviceName: "Pixel", Timezone: "Asia/Jakarta"}
	d, created, err := e.svc.RegisterDevice(ctx, personal(alice), in)
	if err != nil || !created {
		t.Fatalf("first registration: %v created=%v", err, created)
	}
	in.Token = "tok-B" // FCM rotated the token for the same install
	d2, created, err := e.svc.RegisterDevice(ctx, personal(alice), in)
	if err != nil || created || d2.ID != d.ID {
		t.Fatalf("refresh must update in place: %v created=%v %+v", err, created, d2)
	}
	if devs, _ := e.store.Devices(ctx, alice); len(devs) != 1 || devs[0].Token != "tok-B" {
		t.Fatalf("devices: %+v", devs)
	}

	// A token seen under another account moves: the previous owner on a shared phone stops being notified.
	if _, _, err := e.svc.RegisterDevice(ctx, personal(bob), service.DeviceInput{Platform: "android", Token: "tok-B", DeviceID: "dev-9"}); err != nil {
		t.Fatal(err)
	}
	if devs, _ := e.store.Devices(ctx, alice); len(devs) != 0 {
		t.Fatalf("alice must no longer own the token: %+v", devs)
	}
	if devs, _ := e.store.Devices(ctx, bob); len(devs) != 1 {
		t.Fatalf("bob owns it now: %+v", devs)
	}

	// Ownership: alice cannot delete bob's device, and the call looks the same either way.
	if err := e.svc.DeleteDevice(ctx, personal(alice), "dev-9"); err != nil {
		t.Fatal(err)
	}
	if devs, _ := e.store.Devices(ctx, bob); len(devs) != 1 {
		t.Fatal("alice deleted bob's device")
	}
	if err := e.svc.DeleteDevice(ctx, personal(bob), "dev-9"); err != nil {
		t.Fatal(err)
	}
	if devs, _ := e.store.Devices(ctx, bob); len(devs) != 0 {
		t.Fatal("bob's own delete must work")
	}
	if err := e.svc.DeleteDevice(ctx, personal(bob), "dev-9"); err != nil {
		t.Fatalf("delete is idempotent: %v", err)
	}

	for name, in := range map[string]service.DeviceInput{
		"platform":  {Platform: "palm", Token: "t"},
		"no token":  {Platform: "web"},
		"space":     {Platform: "web", Token: "a b"},
		"timezone":  {Platform: "web", Token: "t", Timezone: "Mars/Base"},
		"device id": {Platform: "web", Token: "t", DeviceID: "a b!"},
	} {
		var ve *domain.ValidationError
		if _, _, err := e.svc.RegisterDevice(ctx, personal(alice), in); !errors.As(err, &ve) {
			t.Errorf("%s: want validation error, got %v", name, err)
		}
	}
}

func TestHome(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	h, err := e.svc.Home(ctx, personal(alice), child)
	if err != nil || h.NextVisit != nil || len(h.Attention) != 0 || h.NewLabResults != 0 || h.HasUnreadNotifications {
		t.Fatalf("empty member: %v %+v", err, h)
	}
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindVisit})
	if h, _ := e.svc.Home(ctx, personal(alice), child); !h.HasUnreadNotifications {
		t.Fatal("unread flag")
	}
	if _, err := e.svc.Home(ctx, personal(bob), child); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Fatalf("someone else's family member: %v", err)
	}
	if _, err := e.svc.Home(ctx, personal(alice), "nope"); err == nil {
		t.Fatal("family_member_id must be a uuid")
	}
	if _, err := e.svc.Home(ctx, staff(alice), child); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff context: %v", err)
	}
}

type labs struct{}

func (labs) Contribute(_ context.Context, _, _ string, h *service.Home) error {
	h.NewLabResults = 1
	h.Attention = append(h.Attention, map[string]any{"kind": "lab"})
	return nil
}

func TestHome_SourcesContribute(t *testing.T) {
	e := newEnv(service.WithHomeSource(labs{}))
	h, err := e.svc.Home(context.Background(), personal(alice), child)
	if err != nil || h.NewLabResults != 1 || len(h.Attention) != 1 {
		t.Fatalf("%v %+v", err, h)
	}
}
