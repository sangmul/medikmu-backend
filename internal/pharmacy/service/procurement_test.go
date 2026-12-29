package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/pharmacytest"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// fixture is the service on a real Postgres with a clock the test controls.
type fixture struct {
	t     *testing.T
	env   *pharmacytest.Env
	svc   *service.Service
	audit *audit.Memory
	now   time.Time
	ph    authctx.Principal
	ad    authctx.Principal
	st    authctx.Principal
	fi    authctx.Principal
	other authctx.Principal // admin of facility B
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	env := pharmacytest.New(t)
	f := &fixture{t: t, env: env, audit: &audit.Memory{}, now: time.Date(2026, 10, 21, 3, 0, 0, 0, time.UTC)}
	f.svc = service.New(store.New(env.Pool), f.audit, service.WithClock(func() time.Time { return f.now }))
	p := func(role string) authctx.Principal {
		return authctx.Principal{UserID: env.Users[role], FacilityID: env.FacA, Role: role}
	}
	f.ph, f.ad, f.st, f.fi = p("pharmacist"), p("admin"), p("staff"), p("finance")
	f.other = authctx.Principal{UserID: env.Users["admin"], FacilityID: env.FacB, Role: "admin"}
	return f
}

func (f *fixture) supplier(name string, mut func(*service.SupplierInput)) domain.Supplier {
	f.t.Helper()
	in := service.SupplierInput{Name: name, WhatsApp: "6281211110002", Verified: true}
	if mut != nil {
		mut(&in)
	}
	s, err := f.svc.CreateSupplier(context.Background(), f.ph, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) product(name string, mut func(*service.ProductInput)) domain.Product {
	f.t.Helper()
	in := service.ProductInput{Name: name, Group: "Antibiotic", Unit: "bottle", Price: 28000, MinStock: 15}
	if mut != nil {
		mut(&in)
	}
	p, err := f.svc.CreateProduct(context.Background(), f.ph, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) draft(supplier string, lines ...service.LineIn) domain.PurchaseOrder {
	f.t.Helper()
	o, err := f.svc.CreateOrder(context.Background(), f.ph, supplier, lines)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

func TestPurchaseOrderLifecycle(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sup := f.supplier("PBF Mitra", nil)
	amox := f.product("Amoxicillin syrup", nil)
	para := f.product("Paracetamol", nil)

	// numbering starts at PO-1001 per facility; lines with qty 0 are dropped
	o := f.draft(sup.ID, service.LineIn{ProductID: amox.ID, Qty: 22, UnitCost: 17000}, service.LineIn{ProductID: para.ID, Qty: 0, UnitCost: 100})
	if o.Number != "PO-1001" || o.Status != domain.PODraft || o.Kind != domain.KindStandard || len(o.Lines) != 1 || o.Total() != 374000 {
		t.Fatalf("draft: %+v", o)
	}
	if o2 := f.draft(sup.ID, service.LineIn{ProductID: amox.ID, Qty: 1}); o2.Number != "PO-1002" {
		t.Errorf("second number %s", o2.Number)
	}
	// edit the lines while it is a draft
	o, err := f.svc.UpdateOrderLines(ctx, f.ph, o.ID, []service.LineIn{{ProductID: amox.ID, Qty: 30, UnitCost: 17000}, {ProductID: para.ID, Qty: 5, UnitCost: 1000}})
	if err != nil || len(o.Lines) != 2 || o.Total() != 515000 {
		t.Fatalf("update: %+v %v", o, err)
	}
	// send: the WhatsApp text carries the order and nothing is sent by the server
	sent, err := f.svc.SendOrder(ctx, f.ph, o.ID)
	if err != nil || sent.Order.Status != domain.POSent || sent.Order.SentAt == nil {
		t.Fatalf("send: %+v %v", sent, err)
	}
	if !strings.HasPrefix(sent.URL, "https://wa.me/6281211110002?text=Pesanan%20PO-1001") || !strings.Contains(sent.Text, "1. Amoxicillin syrup x 30 bottle") || !strings.Contains(sent.Text, "Rp 515.000") {
		t.Errorf("whatsapp: %q %q", sent.URL, sent.Text)
	}
	// a sent order can no longer be edited, sent again or deleted
	var ite *domain.InvalidTransitionError
	if _, err := f.svc.UpdateOrderLines(ctx, f.ph, o.ID, []service.LineIn{{ProductID: amox.ID, Qty: 1}}); !errors.As(err, &ite) || ite.From != domain.POSent {
		t.Errorf("edit after send: %v", err)
	}
	if _, err := f.svc.SendOrder(ctx, f.ph, o.ID); !errors.As(err, &ite) {
		t.Errorf("second send: %v", err)
	}
	if err := f.svc.DeleteOrder(ctx, f.ph, o.ID); !errors.As(err, &ite) {
		t.Errorf("delete after send: %v", err)
	}
	// the supplier replies: only 15 amoxicillin at a new price; the order's unit cost follows the reply
	f.now = f.now.Add(time.Hour)
	price := int64(17500)
	o, err = f.svc.RecordReply(ctx, f.ph, o.ID, service.ReplyIn{Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 15, Price: &price, Note: "Only 15 in stock"}},
		DeliveryDate: "2026-10-23", DeliveryTime: "10:00", Courier: "Pak Joko", Text: "Amoxicillin 15 dulu, kirim Kamis"})
	if err != nil || o.ReplyKind != "partial" || o.Reply == nil || o.Reply.Courier != "Pak Joko" || o.Lines[0].UnitCost != 17500 {
		t.Fatalf("reply: %+v %v", o, err)
	}
	// a closing reason lands on the lines that were not received
	o, err = f.svc.CloseOrder(ctx, f.ph, o.ID, "Supplier cannot send the rest")
	if err != nil || o.Status != domain.POClosed || o.Lines[0].Note != "Supplier cannot send the rest" || o.Lines[1].Note != "Supplier cannot send the rest" {
		t.Fatalf("close: %+v %v", o, err)
	}
	if _, err := f.svc.CloseOrder(ctx, f.ph, o.ID, "again please"); !errors.As(err, &ite) || ite.From != domain.POClosed {
		t.Errorf("close twice: %v", err)
	}
	got := f.audit.Actions()
	for _, want := range []string{"po.create", "po.update", "po.send", "po.reply", "po.close"} {
		found := false
		for _, a := range got {
			found = found || a == want
		}
		if !found {
			t.Errorf("no audit row %s in %v", want, got)
		}
	}
}

func TestPurchaseOrderRules(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sup := f.supplier("PBF Mitra", nil)
	bare := f.supplier("PBF Tanpa WA", func(in *service.SupplierInput) { in.WhatsApp = "" })
	amox := f.product("Amoxicillin syrup", nil)
	morph := f.product("Morphine", func(in *service.ProductInput) { in.Controlled, in.ControlledKind = true, "narcotic" })
	var ve *domain.ValidationError

	// validation
	for name, lines := range map[string][]service.LineIn{
		"no lines": nil, "only zero lines": {{ProductID: amox.ID, Qty: 0}}, "negative qty": {{ProductID: amox.ID, Qty: -1}}, "negative cost": {{ProductID: amox.ID, Qty: 1, UnitCost: -1}},
		"duplicate product": {{ProductID: amox.ID, Qty: 1}, {ProductID: amox.ID, Qty: 2}}, "bad id": {{ProductID: "x", Qty: 1}},
	} {
		if _, err := f.svc.CreateOrder(ctx, f.ph, sup.ID, lines); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.svc.CreateOrder(ctx, f.ph, sup.ID, []service.LineIn{{ProductID: morph.ID, Qty: 1}}); !errors.Is(err, domain.ErrControlledNotAllowed) {
		t.Errorf("controlled: %v", err)
	}
	if _, err := f.svc.CreateOrder(ctx, f.ph, sup.ID, []service.LineIn{{ProductID: "00000000-0000-4000-8000-0000000000ff", Qty: 1}}); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("unknown product: %v", err)
	}
	if _, err := f.svc.CreateOrder(ctx, f.ph, "00000000-0000-4000-8000-0000000000ff", []service.LineIn{{ProductID: amox.ID, Qty: 1}}); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("unknown supplier: %v", err)
	}
	// roles
	if _, err := f.svc.CreateOrder(ctx, f.st, sup.ID, []service.LineIn{{ProductID: amox.ID, Qty: 1}}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff must not create: %v", err)
	}
	// a supplier without WhatsApp cannot be sent to
	o := f.draft(bare.ID, service.LineIn{ProductID: amox.ID, Qty: 1, UnitCost: 100})
	if _, err := f.svc.SendOrder(ctx, f.ph, o.ID); !errors.Is(err, domain.ErrWhatsAppMissing) {
		t.Errorf("no whatsapp: %v", err)
	}
	// delete a draft; a second delete is 404
	if err := f.svc.DeleteOrder(ctx, f.ph, o.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteOrder(ctx, f.ph, o.ID); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("second delete: %v", err)
	}
	// the other facility sees none of it, and cannot order from this supplier or product
	mine := f.draft(sup.ID, service.LineIn{ProductID: amox.ID, Qty: 1, UnitCost: 100})
	if _, err := f.svc.GetOrder(ctx, f.other, mine.ID); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("foreign get: %v", err)
	}
	if _, err := f.svc.SendOrder(ctx, f.other, mine.ID); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("foreign send: %v", err)
	}
	if _, err := f.svc.CreateOrder(ctx, f.other, sup.ID, []service.LineIn{{ProductID: amox.ID, Qty: 1}}); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("foreign supplier: %v", err)
	}
	if p, _ := f.svc.ListOrders(ctx, f.other, service.POList{}); len(p.Orders) != 0 {
		t.Error("foreign list")
	}
	// the supplier cannot be deleted while an order refers to it
	if err := f.svc.DeleteSupplier(ctx, f.ad, sup.ID); !errors.Is(err, domain.ErrSupplierInUse) {
		t.Errorf("supplier with an order: %v", err)
	}
	// list filters
	if p, err := f.svc.ListOrders(ctx, f.fi, service.POList{Status: "draft,sent", Q: "1002"}); err != nil || len(p.Orders) != 1 {
		t.Errorf("list: %+v %v", p, err)
	}
	if _, err := f.svc.ListOrders(ctx, f.fi, service.POList{Status: "gone"}); !errors.As(err, &ve) {
		t.Errorf("bad status: %v", err)
	}
}

func TestReplyValidation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sup := f.supplier("PBF Mitra", nil)
	amox := f.product("Amoxicillin syrup", nil)
	para := f.product("Paracetamol", nil)
	o := f.draft(sup.ID, service.LineIn{ProductID: amox.ID, Qty: 20, UnitCost: 100})
	var ite *domain.InvalidTransitionError
	if _, err := f.svc.RecordReply(ctx, f.ph, o.ID, service.ReplyIn{Text: "ok"}); !errors.As(err, &ite) {
		t.Errorf("reply on a draft: %v", err)
	}
	if _, err := f.svc.SendOrder(ctx, f.ph, o.ID); err != nil {
		t.Fatal(err)
	}
	neg := int64(-1)
	var ve *domain.ValidationError
	for name, c := range map[string]struct {
		in   service.ReplyIn
		want error
	}{
		"line not on the order": {service.ReplyIn{Lines: []service.ReplyLineIn{{ProductID: para.ID, CanSupply: 1}}, Text: "ok"}, domain.ErrReplyLineNotOnOrder},
		"more than ordered":     {service.ReplyIn{Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 21}}, Text: "ok"}, domain.ErrReplyExceedsOrder},
	} {
		if _, err := f.svc.RecordReply(ctx, f.ph, o.ID, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]service.ReplyIn{
		"negative price":      {Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 1, Price: &neg}}, Text: "ok"},
		"past delivery date":  {Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 1}}, DeliveryDate: "2026-10-20"},
		"bad delivery time":   {Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 1}}, DeliveryTime: "25:00"},
		"nothing and no text": {Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 0}}, Text: ""},
	} {
		if _, err := f.svc.RecordReply(ctx, f.ph, o.ID, in); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a full reply; today is a valid delivery date; a text is not needed when something can be supplied
	got, err := f.svc.RecordReply(ctx, f.ph, o.ID, service.ReplyIn{Lines: []service.ReplyLineIn{{ProductID: amox.ID, CanSupply: 20}}, DeliveryDate: "2026-10-21"})
	if err != nil || got.ReplyKind != "full" {
		t.Errorf("full reply: %+v %v", got, err)
	}
	// declining closes the order with the first 120 characters as the note
	long := strings.Repeat("x", 200)
	got, err = f.svc.DeclineOrder(ctx, f.ph, o.ID, long)
	if err != nil || got.Status != domain.POClosed || got.Lines[0].Note != "Supplier declined: "+strings.Repeat("x", 120) {
		t.Errorf("decline: %+v %v", got, err)
	}
}

func TestRepOrderFlowAndPin(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sup := f.supplier("PBF Karya Medika", func(in *service.SupplierInput) {
		in.DiscountPct, in.DiscountAbove, in.CreditLimit = 2, 400000, 25000000
	})
	para := f.product("Paracetamol syrup", func(in *service.ProductInput) { in.Group = "Analgesic cold chain" })
	ibu := f.product("Ibuprofen", nil)
	// last price of paracetamol: a received batch cost of 11000
	if _, err := f.svc.ReceiveStock(ctx, f.ph, service.ReceiveInput{ProductID: para.ID, BatchNo: "P1", Expiry: "2027-06-30", Qty: 5, UnitCost: ptr(int64(11000))}); err != nil {
		t.Fatal(err)
	}
	in := service.RepIn{SupplierID: sup.ID, Name: "Budi Santoso", Phone: "081355550001", Delivery: "Besok pagi", Note: "Harga paracetamol naik",
		Lines: []service.LineIn{{ProductID: para.ID, Qty: 40, UnitCost: 11500}, {ProductID: ibu.ID, Qty: 10, UnitCost: 2000}}}
	if _, err := f.svc.CreateRepOrder(ctx, f.fi, in); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance must not enter rep orders: %v", err)
	}
	bad := in
	bad.Name = "B"
	var ve *domain.ValidationError
	if _, err := f.svc.CreateRepOrder(ctx, f.st, bad); !errors.As(err, &ve) {
		t.Errorf("short rep name: %v", err)
	}
	bad = in
	bad.Lines = []service.LineIn{{ProductID: "00000000-0000-4000-8000-0000000000ff", Qty: 1, UnitCost: 1}}
	if _, err := f.svc.CreateRepOrder(ctx, f.st, bad); !errors.Is(err, domain.ErrLineProductUnknown) {
		t.Errorf("unknown product on a rep order: %v", err)
	}
	// staff enters it; subtotal 480000 is above 400000, so the 2% agreement applies: 9600
	o, err := f.svc.CreateRepOrder(ctx, f.st, in)
	if err != nil || o.Status != domain.POAwaiting || o.Kind != domain.KindRep || o.Rep == nil || o.Rep.Name != "Budi Santoso" || o.Discount != 9600 || o.Total() != 470400 {
		t.Fatalf("rep order: %+v %v", o, err)
	}
	// editing the lines recomputes the discount from the snapshot, not from the supplier row
	if _, err := f.svc.UpdateSupplier(ctx, f.ph, sup.ID, service.SupplierInput{Name: "PBF Karya Medika", Verified: true, DiscountPct: 50}); err != nil {
		t.Fatal(err)
	}
	o2, err := f.svc.UpdateOrderLines(ctx, f.ph, o.ID, []service.LineIn{{ProductID: para.ID, Qty: 10, UnitCost: 11500}})
	if err != nil || o2.Discount != 0 {
		t.Fatalf("edit below the threshold: %+v %v", o2, err)
	}
	if o2, err = f.svc.UpdateOrderLines(ctx, f.ph, o.ID, []service.LineIn{{ProductID: para.ID, Qty: 40, UnitCost: 11500}, {ProductID: ibu.ID, Qty: 10, UnitCost: 2000}}); err != nil || o2.Discount != 9600 {
		t.Fatalf("edit back: %+v %v", o2, err)
	}
	// review: a price above the last one and the rep's note make it not clear; the supplier is verified? it was saved with Verified true
	rv, err := f.svc.ReviewRepOrder(ctx, f.ph, o.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rv.Clear || len(rv.Checks) != 4 || rv.Checks[0].ID != "prices" || rv.Checks[0].OK || !strings.Contains(rv.Checks[0].Detail, "Paracetamol syrup: +4.5%") {
		t.Errorf("checks: %+v", rv.Checks)
	}
	if !rv.Lines[0].ColdBox || rv.Lines[0].Tag != "up" || rv.Lines[0].LastPrice == nil || *rv.Lines[0].LastPrice != 11000 || rv.Lines[1].Tag != "new" || rv.Lines[1].LastPrice != nil {
		t.Errorf("lines: %+v", rv.Lines)
	}
	if !rv.Checks[1].OK || !rv.Checks[2].OK || rv.Checks[3].ID != "note" || rv.Checks[3].OK {
		t.Errorf("credit/verified/note: %+v", rv.Checks)
	}
	// only the pharmacist approves, and only with the PIN
	if _, err := f.svc.ConfirmRepOrder(ctx, f.ad, o.ID, "123456"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin must not confirm: %v", err)
	}
	if _, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "123456"); !errors.Is(err, domain.ErrPinNotSet) {
		t.Errorf("no pin: %v", err)
	}
	if err := f.svc.SetPin(ctx, f.st, "482913", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff must not set a pin: %v", err)
	}
	for _, p := range []string{"123", "1234567", "12a456", ""} {
		if err := f.svc.SetPin(ctx, f.ph, p, ""); !errors.As(err, &ve) {
			t.Errorf("pin %q: %v", p, err)
		}
	}
	if err := f.svc.SetPin(ctx, f.ph, "482913", ""); err != nil {
		t.Fatal(err)
	}
	// changing an existing PIN needs the current one
	var invalid *domain.PinInvalidError
	if err := f.svc.SetPin(ctx, f.ph, "111111", "000000"); !errors.As(err, &invalid) || invalid.TriesLeft != 4 {
		t.Errorf("change with a wrong current pin: %v", err)
	}
	// wrong tries count down, the 5th locks for 15 minutes, a correct PIN is refused while locked
	for left := 3; left >= 1; left-- {
		if _, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "000000"); !errors.As(err, &invalid) || invalid.TriesLeft != left {
			t.Fatalf("expected %d tries left, got %v", left, err)
		}
	}
	var locked *domain.PinLockedError
	if _, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "000000"); !errors.As(err, &locked) || locked.RetryAfter != domain.PinLockFor {
		t.Fatalf("5th wrong try must lock: %v", err)
	}
	if _, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "482913"); !errors.As(err, &locked) {
		t.Errorf("a correct pin while locked: %v", err)
	}
	f.now = f.now.Add(domain.PinLockFor + time.Second)
	// after the lock the counter started again; a correct PIN confirms and resets it
	if _, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "000000"); !errors.As(err, &invalid) || invalid.TriesLeft != 4 {
		t.Errorf("tries after the lock: %v", err)
	}
	conf, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "482913")
	if err != nil || conf.Status != domain.POSent || conf.SentAt == nil {
		t.Fatalf("confirm: %+v %v", conf, err)
	}
	var ite *domain.InvalidTransitionError
	if _, err := f.svc.ConfirmRepOrder(ctx, f.ph, o.ID, "482913"); !errors.As(err, &ite) {
		t.Errorf("confirm twice: %v", err)
	}
	// the PIN never reaches the audit trail
	for _, e := range f.audit.Entries {
		for k, v := range e.Metadata {
			if s, ok := v.(string); ok && (strings.Contains(s, "482913") || strings.Contains(k, "pin")) {
				t.Errorf("audit row %s holds the pin: %v", e.Action, e.Metadata)
			}
		}
	}
	// reject another rep order: every line is noted, it is closed
	r, err := f.svc.CreateRepOrder(ctx, f.st, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RejectRepOrder(ctx, f.ph, r.ID, "no"); !errors.As(err, &ve) {
		t.Errorf("short reason: %v", err)
	}
	rj, err := f.svc.RejectRepOrder(ctx, f.ad, r.ID, "Price too high, ask again next week")
	if err != nil || rj.Status != domain.POClosed || rj.Lines[0].Note != "Rejected: Price too high, ask again next week" || rj.Lines[1].Note == "" {
		t.Errorf("reject: %+v %v", rj, err)
	}
	// a standard order is not a rep order
	std := f.draft(sup.ID, service.LineIn{ProductID: ibu.ID, Qty: 1, UnitCost: 100})
	if _, err := f.svc.ReviewRepOrder(ctx, f.ph, std.ID); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("review of a standard order: %v", err)
	}
	if _, err := f.svc.RejectRepOrder(ctx, f.ph, std.ID, "not a rep order"); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("reject of a standard order: %v", err)
	}
}

func TestReviewCreditAndUnverified(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	over := f.supplier("PBF Over", func(in *service.SupplierInput) { in.CreditLimit, in.Verified = 1000000, false })
	free := f.supplier("PBF Free", func(in *service.SupplierInput) { in.CreditLimit = 0 })
	ibu := f.product("Ibuprofen", nil)
	mk := func(sup string, qty int, cost int64) domain.PurchaseOrder {
		o, err := f.svc.CreateRepOrder(ctx, f.st, service.RepIn{SupplierID: sup, Name: "Budi", Lines: []service.LineIn{{ProductID: ibu.ID, Qty: qty, UnitCost: cost}}})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	// an order already sent to the supplier counts against the credit limit
	sent := f.draft(over.ID, service.LineIn{ProductID: ibu.ID, Qty: 100, UnitCost: 5000}) // 500000
	if _, err := f.svc.SendOrder(ctx, f.ph, sent.ID); err != nil {
		t.Fatal(err)
	}
	rv, err := f.svc.ReviewRepOrder(ctx, f.ph, mk(over.ID, 100, 6000).ID) // 600000 + 500000 > 1000000
	if err != nil {
		t.Fatal(err)
	}
	if rv.Checks[1].OK || rv.Checks[2].OK || rv.Clear || rv.Lines[0].Tag != "up" || !strings.Contains(rv.Checks[1].Detail, "Rp 1.100.000 dari Rp 1.000.000") {
		t.Errorf("over the limit and unverified: %+v", rv.Checks)
	}
	// no limit set: ok; no note: three checks; a clean order is clear
	clean, err := f.svc.ReviewRepOrder(ctx, f.ph, mk(free.ID, 1, 100).ID)
	if err != nil || len(clean.Checks) != 3 || !clean.Clear {
		t.Errorf("clean: %+v %v", clean, err)
	}
	// the last price falls back to another order's line: 5000 on the sent order above
	same, _ := f.svc.CreateRepOrder(ctx, f.st, service.RepIn{SupplierID: free.ID, Name: "Budi", Lines: []service.LineIn{{ProductID: ibu.ID, Qty: 1, UnitCost: 5000}}})
	if rv, _ = f.svc.ReviewRepOrder(ctx, f.ph, same.ID); rv.Lines[0].Tag != "usual" || rv.Lines[0].Pct == nil || *rv.Lines[0].Pct != 0 {
		t.Errorf("equal price: %+v", rv.Lines[0])
	}
	cheaper, _ := f.svc.CreateRepOrder(ctx, f.st, service.RepIn{SupplierID: free.ID, Name: "Budi", Lines: []service.LineIn{{ProductID: ibu.ID, Qty: 1, UnitCost: 4000}}})
	if rv, _ = f.svc.ReviewRepOrder(ctx, f.ph, cheaper.ID); rv.Lines[0].Tag != "down" || *rv.Lines[0].Pct != -20 {
		t.Errorf("lower price: %+v", rv.Lines[0])
	}
}

func TestReorderSuggestions(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sup := f.supplier("PBF Mitra", nil)
	amox := f.product("Amoxicillin syrup", func(in *service.ProductInput) { in.SupplierID = sup.ID })
	f.product("Ambroxol syrup", nil) // under its minimum without a supplier
	f.product("Morphine", func(in *service.ProductInput) { in.Controlled, in.ControlledKind, in.MinStock = true, "narcotic", 5 })
	f.product("Vitamin C", func(in *service.ProductInput) { in.MinStock = 0 }) // no minimum: never suggested
	if _, err := f.svc.ReceiveStock(ctx, f.ph, service.ReceiveInput{ProductID: amox.ID, BatchNo: "A1", Expiry: "2027-06-30", Qty: 8, UnitCost: ptr(int64(17000))}); err != nil {
		t.Fatal(err)
	}
	ro, err := f.svc.Reorder(ctx, f.ad)
	if err != nil || len(ro.Suggestions) != 1 || ro.Suggestions[0].SupplierName != "PBF Mitra" || len(ro.Unassigned) != 1 || ro.Unassigned[0] != "Ambroxol syrup" {
		t.Fatalf("%+v %v", ro, err)
	}
	if l := ro.Suggestions[0].Lines[0]; l.SuggestedQty != 22 || l.UnitCost != 17000 || l.SellableQty != 8 {
		t.Errorf("line: %+v", l)
	}
	// an open draft counts as on order (so a created draft stops being suggested), and is reported apart as on_order_draft
	f.draft(sup.ID, service.LineIn{ProductID: amox.ID, Qty: 10, UnitCost: 17000})
	ro, _ = f.svc.Reorder(ctx, f.ad)
	if len(ro.Suggestions) != 1 {
		t.Fatalf("a partly covered need is still suggested: %+v", ro)
	}
	if l := ro.Suggestions[0].Lines[0]; l.OnOrder != 10 || l.OnOrderDraft != 10 || l.SuggestedQty != 12 {
		t.Errorf("draft of 10: %+v", l)
	}
	o := f.draft(sup.ID, service.LineIn{ProductID: amox.ID, Qty: 12, UnitCost: 17000})
	if ro, _ = f.svc.Reorder(ctx, f.ad); len(ro.Suggestions) != 0 {
		t.Errorf("drafts covering the need must stop the suggestion: %+v", ro)
	}
	// sending moves a draft's quantity out of on_order_draft but keeps it on order
	if _, err := f.svc.SendOrder(ctx, f.ph, o.ID); err != nil {
		t.Fatal(err)
	}
	if ro, _ = f.svc.Reorder(ctx, f.ad); len(ro.Suggestions) != 0 {
		t.Errorf("a sent order must count as on order: %+v", ro)
	}
	if _, err := f.svc.Reorder(ctx, f.st); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
}

func TestWhatsAppHelpers(t *testing.T) {
	o := domain.PurchaseOrder{Number: "PO-1003", Lines: []domain.POLine{{Name: "Amoxicillin syrup", Strength: "125 mg / 5 mL", Qty: 22, Unit: "bottle", UnitCost: 17000}, {Name: "Vitamin C", Qty: 2, Unit: "strip", UnitCost: 500}}}
	text := service.WhatsAppText(o)
	if !strings.HasPrefix(text, "Pesanan PO-1003\n1. Amoxicillin syrup 125 mg / 5 mL x 22 bottle\n2. Vitamin C x 2 strip\n") || !strings.Contains(text, "Total sekitar Rp 375.000.") {
		t.Errorf("text: %q", text)
	}
	if u := service.WhatsAppURL("6281211110002", "a b\nc"); u != "https://wa.me/6281211110002?text=a%20b%0Ac" {
		t.Errorf("url: %q", u)
	}
}

func ptr[T any](v T) *T { return &v }
