package service_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func (f *fixture) controlled(name, kind string) domain.Product {
	return f.product(name, func(in *service.ProductInput) {
		in.Controlled, in.ControlledKind, in.RxOnly, in.MinStock = true, kind, true, 0
	})
}

// stockControlled receives qty of a controlled product in a batch (witness: the nurse).
func (f *fixture) stockControlled(p domain.Product, batch string, qty int) {
	f.t.Helper()
	_, err := f.svc.ReceiveStock(context.Background(), f.ph, service.ReceiveInput{ProductID: p.ID, BatchNo: batch, Expiry: "2028-01-31", Qty: qty,
		UnitCost: ptr(int64(4000)), WitnessID: f.env.Users["nurse"]})
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
}

func TestControlledOrderAndForms(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sup := f.supplier("PBF Narkotika", nil)
	cod := f.controlled("Codeine tablet", "narcotic")
	mor := f.controlled("Morphine", "narcotic")
	dia := f.controlled("Diazepam", "psychotropic")
	plain := f.product("Paracetamol", nil)
	lines := []service.LineIn{{ProductID: cod.ID, Qty: 100, UnitCost: 4000}, {ProductID: dia.ID, Qty: 200, UnitCost: 1500}, {ProductID: mor.ID, Qty: 10, UnitCost: 38000}}

	if _, err := f.svc.CreateControlledOrder(ctx, f.ph, sup.ID, []service.LineIn{{ProductID: plain.ID, Qty: 1}}); !errors.Is(err, domain.ErrNotControlledProduct) {
		t.Errorf("plain product: %v", err)
	}
	if _, err := f.svc.CreateControlledOrder(ctx, f.st, sup.ID, lines); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if _, err := f.svc.CreateOrder(ctx, f.ph, sup.ID, []service.LineIn{{ProductID: cod.ID, Qty: 1}}); !errors.Is(err, domain.ErrControlledNotAllowed) {
		t.Errorf("standard order with a controlled drug: %v", err)
	}
	o, err := f.svc.CreateControlledOrder(ctx, f.ad, sup.ID, lines) // the admin may draft
	if err != nil {
		t.Fatal(err)
	}
	if o.Kind != domain.KindControlled || o.Status != domain.PODraft || len(o.Forms) != 3 {
		t.Fatalf("order: %+v", o)
	}
	// one narcotic per form (3 copies), the psychotropics together (2 copies)
	want := []struct {
		number string
		copies int
		n      int
	}{{"SP-N-2026-001", 3, 1}, {"SP-N-2026-002", 3, 1}, {"SP-P-2026-001", 2, 1}}
	for i, w := range want {
		if g := o.Forms[i]; g.Number != w.number || g.Copies != w.copies || len(g.ProductIDs) != w.n || g.SignedAt != nil {
			t.Errorf("form %d: %+v", i, g)
		}
	}
	st, _ := f.svc.OrderStage(ctx, f.ad, o.ID)
	if st.Stage != "sign" || st.Unsigned != 3 {
		t.Errorf("stage: %+v", st)
	}
	// nothing can be sent while a form is unsigned; the lines are locked
	var fu *domain.FormsUnsignedError
	if _, err := f.svc.SendOrder(ctx, f.ph, o.ID); !errors.As(err, &fu) || fu.Unsigned != 3 {
		t.Errorf("send unsigned: %v", err)
	}
	if _, err := f.svc.UpdateOrderLines(ctx, f.ph, o.ID, []service.LineIn{{ProductID: cod.ID, Qty: 5}}); !errors.Is(err, domain.ErrControlledOrderLocked) {
		t.Errorf("edit: %v", err)
	}
	// signing: pharmacist only, with a SIPA number on file
	if _, err := f.svc.SignForm(ctx, f.ad, o.ID, o.Forms[0].ID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin signs: %v", err)
	}
	if _, err := f.svc.SignForm(ctx, f.ph, o.ID, o.Forms[0].ID); !errors.Is(err, domain.ErrSipaMissing) {
		t.Errorf("no sipa: %v", err)
	}
	if _, err := f.env.Pool.Exec(ctx, `INSERT INTO practitioner_credentials (user_id, sipa_number) VALUES ($1::uuid, 'SIPA-19/2024')`, f.ph.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SignForm(ctx, f.other, o.ID, o.Forms[0].ID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("foreign admin: %v", err)
	}
	if _, err := f.svc.SignForm(ctx, f.ph, o.ID, "00000000-0000-4000-8000-0000000000ff"); !errors.Is(err, domain.ErrFormNotFound) {
		t.Errorf("unknown form: %v", err)
	}
	for i, form := range o.Forms {
		got, err := f.svc.SignForm(ctx, f.ph, o.ID, form.ID)
		if err != nil || got.SignedAt == nil || got.SIPA != "SIPA-19/2024" || got.SignedBy == nil || got.SignedBy.ID != f.ph.UserID {
			t.Fatalf("sign %d: %+v %v", i, got, err)
		}
		if i == 0 {
			if _, err := f.svc.SignForm(ctx, f.ph, o.ID, form.ID); !errors.Is(err, domain.ErrFormSigned) {
				t.Errorf("twice: %v", err)
			}
		}
	}
	// the SIPA is copied at signing time: changing the credential later does not change the form
	_, _ = f.env.Pool.Exec(ctx, `UPDATE practitioner_credentials SET sipa_number = 'NEW' WHERE user_id = $1::uuid`, f.ph.UserID)
	pr, err := f.svc.FormPrint(ctx, f.ad, o.Forms[2].ID)
	if err != nil || pr.Form.SIPA != "SIPA-19/2024" || pr.Pharmacist != "User pharmacist" || pr.Supplier != "PBF Narkotika" || len(pr.Lines) != 1 || pr.Lines[0].Qty != 200 || pr.PONumber != o.Number {
		t.Errorf("print: %+v %v", pr, err)
	}
	if _, err := f.svc.FormPrint(ctx, f.other, o.Forms[2].ID); !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrFormNotFound) {
		t.Errorf("foreign print: %v", err)
	}
	if st, _ = f.svc.OrderStage(ctx, f.ph, o.ID); st.Stage != "sign" || st.Unsigned != 0 {
		t.Errorf("stage after signing: %+v", st)
	}
	sent, err := f.svc.SendOrder(ctx, f.ph, o.ID)
	if err != nil || sent.Order.Status != domain.POSent {
		t.Fatalf("send: %v", err)
	}
	if st, _ = f.svc.OrderStage(ctx, f.ph, o.ID); st.Stage != "send" {
		t.Errorf("stage sent: %+v", st)
	}
	price := int64(4000)
	if _, err := f.svc.RecordReply(ctx, f.ph, o.ID, service.ReplyIn{Lines: []service.ReplyLineIn{{ProductID: cod.ID, CanSupply: 100, Price: &price}}, Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = f.svc.OrderStage(ctx, f.ph, o.ID); st.Stage != "check" {
		t.Errorf("stage replied: %+v", st)
	}
	if _, err := f.svc.SignForm(ctx, f.ph, o.ID, o.Forms[0].ID); !errors.Is(err, domain.ErrPOAlreadySent) {
		t.Errorf("sign after send: %v", err)
	}
	// a standard order is not a controlled order
	std := f.draft(sup.ID, service.LineIn{ProductID: plain.ID, Qty: 1, UnitCost: 1})
	if _, err := f.svc.OrderStage(ctx, f.ph, std.ID); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("stage of a standard order: %v", err)
	}
	// numbering continues per kind and year
	o2, err := f.svc.CreateControlledOrder(ctx, f.ph, sup.ID, []service.LineIn{{ProductID: cod.ID, Qty: 5, UnitCost: 4000}})
	if err != nil || o2.Forms[0].Number != "SP-N-2026-003" {
		t.Errorf("second order: %+v %v", o2.Forms, err)
	}
	// the order carries its forms when read back, and a delivery needs a witness from the pharmacist
	got, _ := f.svc.GetOrder(ctx, f.ph, o.ID)
	if len(got.Forms) != 3 || got.Forms[0].SignedAt == nil {
		t.Errorf("get: %+v", got.Forms)
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.ad, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(cod.ID, 1, "C1", "2028-01-31", "")}}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin receives a controlled order: %v", err)
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(cod.ID, 1, "C1", "2028-01-31", "")}}); !errors.Is(err, domain.ErrWitnessRequired) {
		t.Errorf("no witness: %v", err)
	}
	res, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{WitnessID: f.env.Users["nurse"], Lines: []domain.ReceiptLine{rl(cod.ID, 100, "C1", "2028-01-31", "")}})
	if err != nil || res.Batches[0].Qty != 100 {
		t.Fatalf("receive: %v", err)
	}
	mv, _ := f.svc.ListMovements(ctx, f.ph, service.MovementList{})
	if mv.Movements[0].Witness == nil || mv.Movements[0].Witness.ID != f.env.Users["nurse"] {
		t.Errorf("the movement lacks the witness: %+v", mv.Movements[0])
	}
}

func TestControlledCountMatrix(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cod := f.controlled("Codeine tablet", "narcotic")
	dia := f.controlled("Diazepam", "psychotropic")
	f.stockControlled(cod, "CD-1", 30)
	f.stockControlled(cod, "CD-2", 10) // the newest batch
	f.stockControlled(dia, "DZ-1", 120)
	nurse := f.env.Users["nurse"]
	lines := func(c, d int, reason string) []domain.CountLine {
		return []domain.CountLine{{ProductID: cod.ID, Counted: c, Reason: reason}, {ProductID: dia.ID, Counted: d}}
	}
	cp, _ := f.svc.ListControlledProducts(ctx, f.ad)
	if len(cp) != 2 || cp[0].Name != "Codeine tablet" || cp[0].Balance != 40 || cp[0].LastCount != nil {
		t.Fatalf("products: %+v", cp)
	}
	var du *domain.DifferenceUnexplainedError
	var ve *domain.ValidationError
	for name, c := range map[string]struct {
		who authctx.Principal
		in  service.CountIn
		err error
	}{
		"admin":           {f.ad, service.CountIn{WitnessID: nurse, Lines: lines(40, 120, "")}, domain.ErrForbidden},
		"no witness":      {f.ph, service.CountIn{Lines: lines(40, 120, "")}, domain.ErrCountWitnessRequired},
		"same witness":    {f.ph, service.CountIn{WitnessID: f.ph.UserID, Lines: lines(40, 120, "")}, domain.ErrWitnessSame},
		"staff witness":   {f.ph, service.CountIn{WitnessID: f.env.Users["staff"], Lines: lines(40, 120, "")}, domain.ErrWitnessInvalid},
		"stranger":        {f.ph, service.CountIn{WitnessID: "00000000-0000-4000-8000-0000000000ff", Lines: lines(40, 120, "")}, domain.ErrWitnessInvalid},
		"missing product": {f.ph, service.CountIn{WitnessID: nurse, Lines: lines(40, 120, "")[:1]}, domain.ErrCountIncomplete},
		"no lines":        {f.ph, service.CountIn{WitnessID: nurse}, domain.ErrCountIncomplete},
	} {
		if _, err := f.svc.CreateCount(ctx, c.who, c.in); !errors.Is(err, c.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: nurse, Lines: lines(-1, 120, "")}); !errors.As(err, &ve) {
		t.Errorf("negative: %v", err)
	}
	if _, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: nurse, Lines: append(lines(40, 120, ""), domain.CountLine{ProductID: dia.ID, Counted: 1})}); !errors.As(err, &ve) {
		t.Errorf("duplicate: %v", err)
	}
	// a difference without a reason is refused and nothing is booked
	if _, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: nurse, Lines: lines(38, 120, "")}); !errors.As(err, &du) || du.ProductID != cod.ID {
		t.Errorf("unexplained: %v", err)
	}
	if p, _ := f.svc.ListCounts(ctx, f.ph, "", "", 0, ""); len(p.Counts) != 0 {
		t.Error("a refused count was stored")
	}
	if cp, _ = f.svc.ListControlledProducts(ctx, f.ad); cp[0].Balance != 40 {
		t.Errorf("a refused count moved stock: %+v", cp[0])
	}
	// no difference
	c0, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: nurse, Lines: lines(40, 120, "")})
	if err != nil || c0.Differences != 0 || len(c0.Lines) != 2 {
		t.Fatalf("no difference: %+v %v", c0, err)
	}
	// a deficit of 12 comes from the newest batch (10) and then the older one (2)
	f.now = f.now.Add(time.Hour)
	c1, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: nurse, Lines: lines(28, 120, "Spilled while counting")})
	if err != nil || c1.Differences != 1 || c1.Lines[0].Expected != 40 || c1.Lines[0].Counted != 28 || c1.Witness.ID != nurse || c1.By.ID != f.ph.UserID {
		t.Fatalf("deficit: %+v %v", c1, err)
	}
	bl, _ := f.svc.ListBatches(ctx, f.ph, service.BatchList{ProductID: cod.ID})
	qty := map[string]int{}
	for _, b := range bl.Batches {
		qty[b.BatchNo] = b.Qty
	}
	if qty["CD-2"] != 0 || qty["CD-1"] != 28 {
		t.Errorf("batches after the deficit: %v", qty)
	}
	// a surplus goes to the newest batch with stock
	f.now = f.now.Add(time.Hour)
	if _, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: nurse, Lines: lines(30, 120, "Found two in the wrong box")}); err != nil {
		t.Fatal(err)
	}
	bl, _ = f.svc.ListBatches(ctx, f.ph, service.BatchList{ProductID: cod.ID})
	for _, b := range bl.Batches {
		qty[b.BatchNo] = b.Qty
	}
	if qty["CD-1"] != 30 || qty["CD-2"] != 0 {
		t.Errorf("batches after the surplus: %v", qty)
	}
	// the latest count shows on the product list; counts list newest first with lines
	if cp, _ = f.svc.ListControlledProducts(ctx, f.ad); cp[0].LastCount == nil || cp[0].LastCount.Counted != 30 || cp[0].LastCount.Expected != 28 || cp[0].Balance != 30 {
		t.Errorf("last count: %+v", cp[0])
	}
	lp, err := f.svc.ListCounts(ctx, f.ad, "", "", 2, "")
	if err != nil || len(lp.Counts) != 2 || lp.Next == "" || lp.Counts[0].Differences != 1 {
		t.Fatalf("counts: %+v %v", lp, err)
	}
	if lp2, _ := f.svc.ListCounts(ctx, f.ad, "", "", 2, lp.Next); len(lp2.Counts) != 1 || lp2.Counts[0].ID != c0.ID {
		t.Errorf("page 2: %+v", lp2)
	}
	if p, _ := f.svc.ListCounts(ctx, f.other, "", "", 0, ""); len(p.Counts) != 0 {
		t.Error("foreign counts")
	}
	// the movements carry the witness and the reason
	mv, _ := f.svc.ListMovements(ctx, f.ph, service.MovementList{ProductID: cod.ID, Type: "adjust"})
	n := 0
	for _, m := range mv.Movements {
		if strings.HasPrefix(m.Reason, "Count difference: ") {
			n++
			if m.Witness == nil || m.Witness.ID != nurse {
				t.Errorf("no witness on %+v", m)
			}
		}
	}
	if n != 3 { // 10 + 2 deficit, 2 surplus
		t.Errorf("difference movements: %d", n)
	}
	if !hasAction(f.audit.Actions(), "controlled.count") {
		t.Error("no audit row for the count")
	}
}

func hasAction(all []string, a string) bool {
	for _, x := range all {
		if x == a {
			return true
		}
	}
	return false
}

func TestStockBookAndSipnap(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cod := f.controlled("Codeine tablet", "narcotic")
	f.now = time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)
	f.stockControlled(cod, "CD-1", 60)
	if _, err := f.svc.Inventory().Deduct(ctx, f.ph.FacilityID, f.ph.UserID, domain.DeductInput{Type: domain.MoveDispense, Ref: "RX-26-004501", Today: f.svc.Today(), Lines: []domain.Line{{ProductID: cod.ID, Qty: 10}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: f.env.Users["nurse"], Lines: []domain.CountLine{{ProductID: cod.ID, Counted: 48, Reason: "Two broken"}}}); err != nil {
		t.Fatal(err)
	}
	// the whole register: balances are the running sum of qty ordered by (at, id)
	bp, err := f.svc.StockBook(ctx, f.ad, cod.ID, "", "", 0, "")
	if err != nil || len(bp.Book.Rows) != 3 || bp.Book.Opening != 0 || bp.Book.Closing != 48 {
		t.Fatalf("book: %+v %v", bp.Book, err)
	}
	sum := 0
	for _, r := range bp.Book.Rows {
		sum += r.Qty
		if r.Balance != sum {
			t.Errorf("balance %d != running sum %d at %+v", r.Balance, sum, r)
		}
	}
	if bp.Book.Rows[1].Ref != "RX-26-004501" || bp.Book.Rows[2].Witness == nil {
		t.Errorf("rows: %+v", bp.Book.Rows)
	}
	// a window that starts after everything: nothing in it, the opening balance is all of it. One around everything: balances stay true.
	// (movement times are the database's clock, so the windows are built from the real date)
	day := func(d int) string { return time.Now().AddDate(0, 0, d).Format("2006-01-02") }
	bp, err = f.svc.StockBook(ctx, f.ad, cod.ID, day(2), "", 0, "")
	if err != nil || bp.Book.Opening != 48 || bp.Book.Closing != 48 || len(bp.Book.Rows) != 0 {
		t.Fatalf("empty window: %+v %v", bp.Book, err)
	}
	bp, err = f.svc.StockBook(ctx, f.ad, cod.ID, day(-2), day(2), 0, "")
	if err != nil || bp.Book.Opening != 0 || bp.Book.Closing != 48 || len(bp.Book.Rows) != 3 || bp.Book.Rows[1].Balance != 50 {
		t.Fatalf("window: %+v %v", bp.Book, err)
	}
	// paging keeps the balances
	p1, _ := f.svc.StockBook(ctx, f.ad, cod.ID, "", "", 2, "")
	if len(p1.Book.Rows) != 2 || p1.Next == "" {
		t.Fatalf("page 1: %+v", p1)
	}
	if p2, _ := f.svc.StockBook(ctx, f.ad, cod.ID, "", "", 2, p1.Next); len(p2.Book.Rows) != 1 || p2.Book.Rows[0].Balance != 48 || p2.Next != "" {
		t.Errorf("page 2: %+v", p2)
	}
	plain := f.product("Paracetamol", nil)
	if _, err := f.svc.StockBook(ctx, f.ad, plain.ID, "", "", 0, ""); !errors.Is(err, domain.ErrNotControlledProduct) {
		t.Errorf("plain: %v", err)
	}
	if _, err := f.svc.StockBook(ctx, f.other, cod.ID, "", "", 0, ""); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign: %v", err)
	}
	if _, err := f.svc.StockBook(ctx, f.st, cod.ID, "", "", 0, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	// SIPNAP of the current month. Due: today (20 Oct on the service clock) is after the 10th, so 10 November, 21 days away
	month := time.Now().Format("2006-01")
	rep, err := f.svc.SipnapReport(ctx, f.ph, month)
	if err != nil || len(rep.Rows) != 3 || rep.Due != "2026-11-10" || rep.DaysLeft != 21 || rep.Rows[1].Balance != 50 || rep.Rows[1].Ref != "RX-26-004501" || rep.Rows[1].Pharmacist != "User pharmacist" {
		t.Fatalf("sipnap: %+v %v", rep, err)
	}
	csv := string(f.svc.CSV(rep))
	if !strings.HasPrefix(csv, "Date and time,Product,Type,Quantity,Balance,Reference,Pharmacist,Witness\n") || !strings.Contains(csv, ",Codeine tablet,dispense,-10,50,RX-26-004501,User pharmacist,") {
		t.Errorf("csv:\n%s", csv)
	}
	if prev, _ := f.svc.SipnapReport(ctx, f.ph, "2001-01"); len(prev.Rows) != 0 {
		t.Errorf("an old month: %+v", prev)
	}
	var ve *domain.ValidationError
	for _, m := range []string{"", "2026-13", "October", "2026-1"} {
		if _, err := f.svc.SipnapReport(ctx, f.ph, m); !errors.As(err, &ve) {
			t.Errorf("month %q: %v", m, err)
		}
	}
	if _, err := f.svc.SipnapReport(ctx, f.fi, month); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance: %v", err)
	}
	if sep, _ := f.svc.SipnapReport(ctx, f.other, month); len(sep.Rows) != 0 {
		t.Error("foreign sipnap")
	}
	for _, a := range []string{"controlled.register_read", "controlled.sipnap_export"} {
		if !hasAction(f.audit.Actions(), a) {
			t.Errorf("no audit row %s", a)
		}
	}
	// early in the month the deadline is this month's 10th
	f.now = time.Date(2026, 10, 7, 3, 0, 0, 0, time.UTC)
	if r, _ := f.svc.SipnapReport(ctx, f.ph, "2026-09"); r.Due != "2026-10-10" || r.DaysLeft != 3 {
		t.Errorf("early due: %+v", r)
	}
}

func TestCSVCellsAreNotFormulas(t *testing.T) {
	f := service.New(nil, nil)
	got := string(f.CSV(service.Sipnap{Rows: []service.SipnapRow{{At: time.Unix(0, 0), Product: "=HYPERLINK(\"x\")", Ref: "+1", Pharmacist: "@a", Witness: "ok"}}}))
	if !strings.Contains(got, `"'=HYPERLINK(""x"")",`) || !strings.Contains(got, ",'+1,'@a,ok") {
		t.Errorf("csv: %s", got)
	}
}

func TestCountDuringDispense(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cod := f.controlled("Codeine tablet", "narcotic")
	f.stockControlled(cod, "CD-1", 100)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = f.svc.Inventory().Deduct(ctx, f.ph.FacilityID, f.ph.UserID, domain.DeductInput{Type: domain.MoveDispense, Ref: "RX", Today: f.svc.Today(), Lines: []domain.Line{{ProductID: cod.ID, Qty: 1}}})
		}()
		go func() {
			defer wg.Done()
			// counts whatever is on the shelf at that moment plus one: a 1 unit surplus each time, or refused if the shelf moved first
			cp, _ := f.svc.ListControlledProducts(ctx, f.ad)
			_, _ = f.svc.CreateCount(ctx, f.ph, service.CountIn{WitnessID: f.env.Users["nurse"], Lines: []domain.CountLine{{ProductID: cod.ID, Counted: cp[0].Balance, Reason: "moved while counting"}}})
		}()
	}
	wg.Wait()
	// whatever interleaving happened, the register equals the shelf and no batch is negative
	bp, err := f.svc.StockBook(ctx, f.ad, cod.ID, "", "", 200, "")
	cp, _ := f.svc.ListControlledProducts(ctx, f.ad)
	if err != nil || bp.Book.Closing != cp[0].Balance || cp[0].Balance < 0 {
		t.Errorf("register %d vs shelf %d (%v)", bp.Book.Closing, cp[0].Balance, err)
	}
	if n := len(bp.Book.Rows); n > 0 && bp.Book.Rows[n-1].Balance != cp[0].Balance {
		t.Errorf("last running balance %d vs shelf %d", bp.Book.Rows[n-1].Balance, cp[0].Balance)
	}
}
