package service_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
)

// sentOrder makes a sent order of two products and returns it.
func (f *fixture) sentOrder() (domain.PurchaseOrder, domain.Supplier, domain.Product, domain.Product) {
	f.t.Helper()
	sup := f.supplier("PBF Mitra", func(in *service.SupplierInput) { in.CreditLimit = 0 })
	a := f.product("Amoxicillin syrup", nil)
	b := f.product("Cefixime", func(in *service.ProductInput) { in.Group = "Antibiotic" })
	o := f.draft(sup.ID, service.LineIn{ProductID: a.ID, Qty: 20, UnitCost: 17000}, service.LineIn{ProductID: b.ID, Qty: 10, UnitCost: 61000})
	if _, err := f.svc.SendOrder(context.Background(), f.ph, o.ID); err != nil {
		f.t.Fatal(err)
	}
	o, _ = f.svc.GetOrder(context.Background(), f.ph, o.ID)
	return o, sup, a, b
}

func rl(product string, n int, batch, expiry, problem string) domain.ReceiptLine {
	return domain.ReceiptLine{ProductID: product, Received: n, BatchNo: batch, Expiry: expiry, Problem: problem}
}

func TestReceiveOrderPartialThenComplete(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	o, _, a, b := f.sentOrder()

	// the first delivery: all amoxicillin, cefixime arrived damaged and goes straight to quarantine
	res, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{DeliveryNote: "SJ-77120", Lines: []domain.ReceiptLine{
		rl(a.ID, 20, "AS-2412", "2028-01-31", ""), rl(b.ID, 5, "CF-2406", "2027-02-28", "Box crushed"), rl(b.ID, 0, "IGNORED", "2027-02-28", "")}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Order.Status != domain.POPartly || res.Order.Lines[0].Received != 20 || res.Order.Lines[1].Received != 5 || len(res.Batches) != 2 {
		t.Fatalf("order: %+v", res.Order)
	}
	if res.Batches[0].Qty != 20 || res.Batches[0].Quarantine != nil || res.Batches[0].UnitCost == nil || *res.Batches[0].UnitCost != 17000 {
		t.Errorf("batch 0: %+v", res.Batches[0])
	}
	if q := res.Batches[1].Quarantine; q == nil || q.Reason != "Box crushed" || res.Batches[1].Qty != 5 {
		t.Errorf("batch 1 must be quarantined: %+v", res.Batches[1])
	}
	if res.Receipt.DeliveryNote != "SJ-77120" || res.Receipt.By.ID != f.ph.UserID {
		t.Errorf("receipt: %+v", res.Receipt)
	}
	// movements carry the order number, the delivery note and the cost
	mv, err := f.svc.ListMovements(ctx, f.ph, service.MovementList{})
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, m := range mv.Movements {
		if m.Type != domain.MoveReceive || m.Ref != "SJ-77120" || m.UnitCost == nil {
			t.Errorf("movement: %+v", m)
		}
		reasons = append(reasons, m.Reason)
	}
	sort.Strings(reasons) // both rows share one transaction time
	if strings.Join(reasons, "|") != "PO-1001|PO-1001, held: Box crushed" {
		t.Errorf("reasons: %v", reasons)
	}
	// only 5 of the 10 are quarantined; the sellable stock is the amoxicillin alone
	sum, _ := f.svc.StockSummary(ctx, f.ph)
	if sum.QuarantinedBatches != 1 {
		t.Errorf("summary: %+v", sum)
	}
	// over-receipt is refused (5 open on cefixime) and nothing from that call remains
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 0, "x", "2028-01-31", ""), rl(b.ID, 6, "CF-2407", "2027-02-28", "")}}); !errors.Is(err, domain.ErrOverReceipt) {
		t.Errorf("over receipt: %v", err)
	}
	// atomic: a good first line and a bad second line leave no batch behind
	bad := domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(b.ID, 2, "CF-ATOMIC", "2027-02-28", ""), rl("00000000-0000-4000-8000-0000000000ff", 1, "ZZ", "2027-02-28", "")}}
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, bad); !errors.Is(err, domain.ErrReceiptLineNotOnOrder) {
		t.Errorf("line not on order: %v", err)
	}
	if bl, _ := f.svc.ListBatches(ctx, f.ph, service.BatchList{Q: "CF-ATOMIC"}); len(bl.Batches) != 0 {
		t.Errorf("a failed receipt left a batch: %+v", bl.Batches)
	}
	if got, _ := f.svc.GetOrder(ctx, f.ph, o.ID); got.Lines[1].Received != 5 || got.Status != domain.POPartly {
		t.Errorf("a failed receipt changed the order: %+v", got)
	}
	// the rest of the cefixime arrives in the same quarantined batch: added to it, cost blended
	res, err = f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(b.ID, 3, "CF-2406", "2027-02-28", "Still crushed")}})
	if err != nil || res.Batches[0].Qty != 8 || res.Batches[0].Quarantine == nil {
		t.Fatalf("add to the held batch: %+v %v", res.Batches, err)
	}
	// a clean delivery into a batch number that is on hold, or the opposite, is a mismatch
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(b.ID, 1, "CF-2406", "2027-02-28", "")}}); !errors.Is(err, domain.ErrBatchStateMismatch) {
		t.Errorf("clean into held: %v", err)
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(b.ID, 1, "CF-2406", "2027-03-31", "")}}); !errors.Is(err, domain.ErrBatchExpiryMismatch) {
		t.Errorf("expiry mismatch: %v", err)
	}
	// completing the order
	res, err = f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(b.ID, 2, "CF-2501", "2027-09-30", "")}})
	if err != nil || res.Order.Status != domain.POReceived {
		t.Fatalf("complete: %+v %v", res.Order, err)
	}
	var ite *domain.InvalidTransitionError
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(b.ID, 1, "CF-9", "2027-09-30", "")}}); !errors.As(err, &ite) || ite.From != domain.POReceived {
		t.Errorf("receive on a received order: %v", err)
	}
	if n := len(f.audit.Actions()); n == 0 {
		t.Error("no audit rows")
	}
}

func TestReceiveOrderValidationAndAccess(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	o, _, a, _ := f.sentOrder()
	var ve *domain.ValidationError
	for name, in := range map[string]domain.ReceiptInput{
		"negative":   {Lines: []domain.ReceiptLine{rl(a.ID, -1, "B", "2028-01-31", "")}},
		"no batch":   {Lines: []domain.ReceiptLine{rl(a.ID, 1, " ", "2028-01-31", "")}},
		"bad expiry": {Lines: []domain.ReceiptLine{rl(a.ID, 1, "B", "31-01-2028", "")}},
		"bad id":     {Lines: []domain.ReceiptLine{rl("nope", 1, "B", "2028-01-31", "")}},
	} {
		if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, in); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 0, "B", "2028-01-31", "")}}); !errors.Is(err, domain.ErrNothingReceived) {
		t.Errorf("nothing: %v", err)
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 1, "B", "2026-10-20", "")}}); !errors.Is(err, domain.ErrBatchExpired) {
		t.Errorf("expired: %v", err)
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.st, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 1, "B", "2028-01-31", "")}}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if _, err := f.svc.ReceiveOrder(ctx, f.other, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 1, "B", "2028-01-31", "")}}); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("foreign facility: %v", err)
	}
	// a draft cannot be received
	d := f.draft(o.SupplierID, service.LineIn{ProductID: a.ID, Qty: 1, UnitCost: 1})
	var ite *domain.InvalidTransitionError
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, d.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 1, "B", "2028-01-31", "")}}); !errors.As(err, &ite) || ite.From != domain.PODraft {
		t.Errorf("draft: %v", err)
	}
}

func TestDeliveryProblems(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	o, _, a, b := f.sentOrder()
	// not booked yet
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Choice: "credit", Note: "Only 15 of 20"}); !errors.Is(err, domain.ErrDeliveryNotBooked) {
		t.Fatalf("not booked: %v", err)
	}
	rc, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{DeliveryNote: "SJ-77120", Lines: []domain.ReceiptLine{rl(a.ID, 15, "AS-1", "2028-01-31", ""), rl(b.ID, 10, "CF-1", "2027-02-28", "")}})
	if err != nil {
		t.Fatal(err)
	}
	cefBatch := rc.Batches[1].ID
	var ve *domain.ValidationError
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "nope", ProductID: a.ID, Note: "xx"}); !errors.As(err, &ve) {
		t.Errorf("unknown type: %v", err)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Choice: "credit", Note: "x"}); !errors.As(err, &ve) {
		t.Errorf("short note: %v", err)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: "00000000-0000-4000-8000-0000000000ff", Choice: "credit", Note: "abc"}); !errors.Is(err, domain.ErrLineNotOnOrder) {
		t.Errorf("not on order: %v", err)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: b.ID, Choice: "credit", Note: "abc"}); !errors.Is(err, domain.ErrNothingMissing) {
		t.Errorf("complete line: %v", err)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Note: "abc"}); !errors.Is(err, domain.ErrChoiceRequired) {
		t.Errorf("no choice: %v", err)
	}
	// short, choice credit: 5 x 17000 = 85000, CN-001
	r, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Choice: "credit", Note: "Only 15 of 20 arrived"})
	if err != nil {
		t.Fatal(err)
	}
	c := r.Outcome.Credit
	if c == nil || c.Number != "CN-001" || c.Amount != 85000 || c.Status != "asked" || *r.Outcome.Problem.Qty != 5 || r.Outcome.Problem.CreditID != c.ID {
		t.Fatalf("credit: %+v", r.Outcome)
	}
	if !strings.Contains(r.Message, "PO-1001, surat jalan SJ-77120") || !strings.Contains(r.Message, "Amoxicillin syrup") || !strings.Contains(r.Next[2], "Rp 85.000") || !strings.HasPrefix(r.WhatsApp, "https://wa.me/6281211110002?text=") {
		t.Errorf("texts: %q %v %q", r.Message, r.Next, r.WhatsApp)
	}
	// the credit note is listed, and receiving it lowers the line and closes the order
	cp, err := f.svc.ListCredits(ctx, f.fi, "asked", "", 0, "")
	if err != nil || len(cp.Credits) != 1 || cp.OpenTotal != 85000 || cp.Credits[0].PONumber != "PO-1001" {
		t.Fatalf("credits: %+v %v", cp, err)
	}
	got, err := f.svc.ReceiveCredit(ctx, f.fi, c.ID)
	if err != nil || got.Status != "received" || got.ReceivedDate == "" {
		t.Fatalf("receive credit: %+v %v", got, err)
	}
	if _, err := f.svc.ReceiveCredit(ctx, f.ph, c.ID); !errors.Is(err, domain.ErrCreditReceived) {
		t.Errorf("twice: %v", err)
	}
	if _, err := f.svc.ReceiveCredit(ctx, f.other, c.ID); !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrCreditNotFound) {
		t.Errorf("foreign: %v", err)
	}
	po, _ := f.svc.GetOrder(ctx, f.ph, o.ID)
	if po.Status != domain.POClosed || po.Lines[0].Qty != 15 || po.Lines[0].Note != "Credit note CN-001 received for 5" {
		t.Errorf("order after credit: %+v", po)
	}
	if cp, _ = f.svc.ListCredits(ctx, f.fi, "asked", "", 0, ""); len(cp.Credits) != 0 || cp.OpenTotal != 0 {
		t.Errorf("open credits: %+v", cp)
	}
	// damaged: the batch must come from this order and goes into quarantine
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "damaged", ProductID: b.ID, Note: "Bottles leaking"}); !errors.Is(err, domain.ErrBatchRequired) {
		t.Errorf("no batch: %v", err)
	}
	other := f.product("Other drug", nil)
	if _, err := f.svc.ReceiveStock(ctx, f.ph, service.ReceiveInput{ProductID: other.ID, BatchNo: "OT-1", Expiry: "2028-01-31", Qty: 3}); err != nil {
		t.Fatal(err)
	}
	ob, _ := f.svc.ListBatches(ctx, f.ph, service.BatchList{Q: "OT-1"})
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "damaged", ProductID: other.ID, BatchID: ob.Batches[0].ID, Note: "Bottles leaking"}); !errors.Is(err, domain.ErrLineNotOnOrder) {
		t.Errorf("product not on order: %v", err)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "damaged", ProductID: b.ID, BatchID: ob.Batches[0].ID, Note: "Bottles leaking"}); !errors.Is(err, domain.ErrBatchRequired) {
		t.Errorf("a batch of another origin: %v", err)
	}
	r, err = f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "damaged", ProductID: b.ID, BatchID: cefBatch, Note: "Bottles leaking"})
	if err != nil || r.Outcome.Credit != nil || !strings.Contains(r.Message, "batch CF-1") {
		t.Fatalf("damaged: %+v %v", r, err)
	}
	qp, _ := f.svc.ListQuarantine(ctx, f.ph)
	bl := qp.Batches
	if len(bl) != 1 || bl[0].Quarantine.Reason != "Rusak: Bottles leaking" {
		t.Errorf("quarantine: %+v", bl)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "cold_chain", ProductID: b.ID, BatchID: cefBatch, Note: "Box warm"}); !errors.Is(err, domain.ErrBatchAlreadyHeld) {
		t.Errorf("already held: %v", err)
	}
	// short expiry needs no note
	if r, err = f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short_expiry", ProductID: a.ID, BatchID: rc.Batches[0].ID}); err != nil {
		t.Errorf("short expiry: %v", err)
	}
}

func TestShortCancelAndWrongPrice(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	o, _, a, b := f.sentOrder()
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 15, "AS-1", "2028-01-31", ""), rl(b.ID, 10, "CF-1", "2027-02-28", "")}}); err != nil {
		t.Fatal(err)
	}
	// "later" leaves the order partly received and makes no credit note
	r, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Choice: "later", Note: "Rest next week"})
	if err != nil || r.Outcome.Credit != nil || r.Outcome.Order.Status != domain.POPartly {
		t.Fatalf("later: %+v %v", r.Outcome.Order, err)
	}
	// wrong price: the charge must be higher; the credit is the difference times what was received
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "wrong_price", ProductID: a.ID, Note: "Invoice 17000"}); !errors.Is(err, domain.ErrPriceNotHigher) {
		t.Errorf("no price: %v", err)
	}
	same := int64(17000)
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "wrong_price", ProductID: a.ID, ChargedPrice: &same, Note: "Invoice 17000"}); !errors.Is(err, domain.ErrPriceNotHigher) {
		t.Errorf("same price: %v", err)
	}
	price := int64(18500)
	r, err = f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "wrong_price", ProductID: a.ID, ChargedPrice: &price, Note: "Invoice shows 18.500"})
	if err != nil || r.Outcome.Credit == nil || r.Outcome.Credit.Amount != 1500*15 {
		t.Fatalf("wrong price: %+v %v", r.Outcome.Credit, err)
	}
	if r.Outcome.Credit.Number != "CN-001" {
		t.Errorf("number %s", r.Outcome.Credit.Number)
	}
	// cancel: the order line comes down to what arrived and the order is complete
	r, err = f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Choice: "cancel", Note: "Cancel the rest"})
	if err != nil || r.Outcome.Order.Status != domain.POReceived || r.Outcome.Order.Lines[0].Qty != 15 || r.Outcome.Order.Lines[0].Note != "Missing 5 cancelled" {
		t.Fatalf("cancel: %+v %v", r.Outcome.Order, err)
	}
	if _, err := f.svc.ReportProblem(ctx, f.ph, o.ID, domain.ProblemInput{Type: "short", ProductID: a.ID, Choice: "cancel", Note: "Cancel again"}); !errors.Is(err, domain.ErrNothingMissing) {
		t.Errorf("after cancel: %v", err)
	}
}

func TestSupplierInvoices(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	o, sup, a, _ := f.sentOrder()
	if _, err := f.svc.ReceiveOrder(ctx, f.ph, o.ID, domain.ReceiptInput{Lines: []domain.ReceiptLine{rl(a.ID, 20, "AS-1", "2028-01-31", "")}}); err != nil {
		t.Fatal(err)
	}
	in := domain.InvoiceInput{SupplierID: sup.ID, Number: "SJ-76802", PONumber: "po-1001", Date: "2026-10-12", Due: "2026-10-28", Amount: 3120000}
	v, err := f.svc.CreateInvoice(ctx, f.fi, in)
	if err != nil {
		t.Fatal(err)
	}
	// received value is 20 x 17000 = 340000; billed 3120000
	if v.Status != "unpaid" || v.PONumber != "PO-1001" || v.Mismatch == nil || *v.Mismatch != 3120000-340000 || v.Overdue {
		t.Errorf("invoice: %+v", v)
	}
	dup := in
	dup.Number = "sj-76802"
	if _, err := f.svc.CreateInvoice(ctx, f.fi, dup); !errors.Is(err, domain.ErrInvoiceExists) {
		t.Errorf("duplicate: %v", err)
	}
	var ve *domain.ValidationError
	for name, c := range map[string]func(*domain.InvoiceInput){
		"due before date": func(i *domain.InvoiceInput) { i.Due = "2026-10-01" }, "no amount": func(i *domain.InvoiceInput) { i.Amount = 0 },
		"bad date": func(i *domain.InvoiceInput) { i.Date = "x" }, "no number": func(i *domain.InvoiceInput) { i.Number = "" },
	} {
		x := in
		x.Number = "N-" + name
		c(&x)
		if _, err := f.svc.CreateInvoice(ctx, f.fi, x); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	unknown := in
	unknown.Number, unknown.PONumber = "SJ-2", "PO-9999"
	if _, err := f.svc.CreateInvoice(ctx, f.fi, unknown); !errors.Is(err, domain.ErrPONotFound) {
		t.Errorf("unknown po: %v", err)
	}
	unknown.PONumber, unknown.SupplierID = "", "00000000-0000-4000-8000-0000000000ff"
	if _, err := f.svc.CreateInvoice(ctx, f.fi, unknown); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("unknown supplier: %v", err)
	}
	if _, err := f.svc.CreateInvoice(ctx, f.st, in); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if _, err := f.svc.CreateInvoice(ctx, f.other, domain.InvoiceInput{SupplierID: sup.ID, Number: "X", Date: "2026-10-12", Due: "2026-10-28", Amount: 1}); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("foreign supplier: %v", err)
	}
	// without an order there is no mismatch; an unpaid invoice past its due date is overdue
	late, err := f.svc.CreateInvoice(ctx, f.ad, domain.InvoiceInput{SupplierID: sup.ID, Number: "SJ-OLD", Date: "2026-09-01", Due: "2026-10-01", Amount: 500000})
	if err != nil || late.Mismatch != nil || !late.Overdue {
		t.Errorf("late: %+v %v", late, err)
	}
	// the supplier's outstanding now counts both unpaid invoices
	sp, _ := f.svc.ListSuppliers(ctx, f.ph, service.SupplierList{})
	if sp.Suppliers[0].Outstanding != 3620000 {
		t.Errorf("outstanding %d", sp.Suppliers[0].Outstanding)
	}
	ls, err := f.svc.ListInvoices(ctx, f.fi, "unpaid", "", "", 1, "")
	if err != nil || len(ls.Invoices) != 1 || ls.Next == "" || ls.UnpaidTotal != 3620000 || ls.Invoices[0].Number != "SJ-OLD" {
		t.Fatalf("page 1: %+v %v", ls, err)
	}
	ls2, err := f.svc.ListInvoices(ctx, f.fi, "unpaid", "", "", 1, ls.Next)
	if err != nil || len(ls2.Invoices) != 1 || ls2.Invoices[0].Number != "SJ-76802" || ls2.Next != "" {
		t.Fatalf("page 2: %+v %v", ls2, err)
	}
	if lb, _ := f.svc.ListInvoices(ctx, f.fi, "", "", "2026-10-15", 0, ""); len(lb.Invoices) != 1 {
		t.Errorf("due_before: %+v", lb)
	}
	// pay: finance and admin only, once
	if _, err := f.svc.PayInvoice(ctx, f.ph, v.ID, "", "", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist pays: %v", err)
	}
	p, err := f.svc.PayInvoice(ctx, f.fi, v.ID, "2026-10-28", "transfer", "TRF-8812")
	if err != nil || p.Status != "paid" || p.PaidOn != "2026-10-28" || p.PaidBy == nil || p.PaidBy.ID != f.fi.UserID || p.Overdue {
		t.Fatalf("pay: %+v %v", p, err)
	}
	if _, err := f.svc.PayInvoice(ctx, f.fi, v.ID, "", "", ""); !errors.Is(err, domain.ErrInvoicePaid) {
		t.Errorf("twice: %v", err)
	}
	if _, err := f.svc.PayInvoice(ctx, f.other, v.ID, "", "", ""); !errors.Is(err, domain.ErrInvoiceNotFound) {
		t.Errorf("foreign: %v", err)
	}
	if _, err := f.svc.PayInvoice(ctx, f.fi, v.ID, "tomorrow", "", ""); !errors.As(err, &ve) {
		t.Errorf("bad date: %v", err)
	}
	if sp, _ = f.svc.ListSuppliers(ctx, f.ph, service.SupplierList{}); sp.Suppliers[0].Outstanding != 500000 {
		t.Errorf("outstanding after payment %d", sp.Suppliers[0].Outstanding)
	}
}
