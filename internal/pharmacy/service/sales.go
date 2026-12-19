package service

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// CartLine is a product and quantity of a counter sale.
type CartLine struct {
	ProductID string
	Qty       int
}

// CounterInput is POST /pharmacy/sales.
type CounterInput struct {
	Cart     []CartLine
	Method   string // cash | qris | debit (debit_card is accepted as debit)
	Paid     int64
	Customer string
}

// CreateCounterSale sells over the counter: no prescription, no rx-only or controlled product, FEFO stock with a `sale` movement per batch.
func (s *Service) CreateCounterSale(ctx context.Context, who authctx.Principal, in CounterInput) (domain.Sale, error) {
	if err := s.access(ctx, who, PH, AD, ST); err != nil {
		return domain.Sale{}, err
	}
	if len(in.Cart) == 0 {
		return domain.Sale{}, domain.ErrCartEmpty
	}
	f := map[string]string{}
	if len(in.Cart) > domain.MaxCartLines {
		f["cart"] = "terlalu banyak baris"
	}
	method := in.Method
	if method == "debit_card" {
		method = domain.MethodDebit
	}
	if method != domain.MethodCash && method != domain.MethodQRIS && method != domain.MethodDebit {
		f["method"] = "harus cash, qris, atau debit_card"
	}
	customer := strings.TrimSpace(in.Customer)
	if utf8.RuneCountInString(customer) > 120 {
		f["customer"] = "maksimal 120 karakter"
	}
	if in.Paid < 0 || in.Paid > domain.MaxFeeAmount {
		f["paid"] = "tidak valid"
	}
	merged := map[string]int{}
	var order []string
	for _, l := range in.Cart {
		if l.Qty < 1 || l.Qty > domain.MaxCartQty {
			f["cart"] = "jumlah harus bilangan bulat 1 sampai " + strconv.Itoa(domain.MaxCartQty)
			continue
		}
		if !uuidRe.MatchString(l.ProductID) {
			return domain.Sale{}, domain.ErrLineProductUnknown
		}
		if _, seen := merged[l.ProductID]; !seen {
			order = append(order, l.ProductID)
		}
		merged[l.ProductID] += l.Qty
	}
	if len(f) > 0 {
		return domain.Sale{}, &domain.ValidationError{Fields: f}
	}
	prods, err := s.store.CartProducts(ctx, who.FacilityID, order)
	if err != nil {
		return domain.Sale{}, err
	}
	var rxOnly []string
	lines := make([]domain.Line, 0, len(order))
	for _, id := range order {
		p, ok := prods[id]
		if !ok || !p.Active {
			return domain.Sale{}, domain.ErrLineProductUnknown
		}
		if p.RxOnly || p.Controlled {
			rxOnly = append(rxOnly, id)
		}
		lines = append(lines, domain.Line{ProductID: id, Name: p.Name, Qty: merged[id]})
	}
	if len(rxOnly) > 0 {
		return domain.Sale{}, &domain.RxRequiredError{ProductIDs: rxOnly}
	}
	sale, _, err := s.store.CompleteSale(ctx, who.FacilityID, who.UserID, domain.SaleInput{Source: domain.SourceCounter, Customer: customer, Method: method, Paid: in.Paid,
		Lines: lines, Today: s.today()})
	if err != nil {
		return domain.Sale{}, err
	}
	// A counter sale is not medical data: it is audited without a patient and without the cart.
	if err := s.rec(ctx, who, "pharmacy.sale", "sale", sale.ID, map[string]any{"number": sale.Number}); err != nil {
		return sale, err
	}
	return sale, nil
}

// SaleList is GET /pharmacy/sales.
type SaleList struct {
	From, To, Source, Method, State, Q string
	Limit                              int
	Cursor                             string
}

// SalePage is a page of sales.
type SalePage struct {
	Rows       []domain.SaleRow
	NextCursor string
	Totals     domain.SaleTotals
}

// ListSales lists the facility's sales, newest first.
func (s *Service) ListSales(ctx context.Context, who authctx.Principal, in SaleList) (SalePage, error) {
	if err := s.access(ctx, who, PH, AD, ST, FI); err != nil {
		return SalePage{}, err
	}
	f := map[string]string{}
	q := domain.SaleQuery{Source: in.Source, Method: in.Method, State: in.State, Limit: in.Limit}
	for name, v := range map[string]string{"from": in.From, "to": in.To} {
		if v == "" {
			continue
		}
		if _, ok := parseDate(v); !ok {
			f[name] = "harus berformat YYYY-MM-DD"
		}
	}
	q.From, q.To = in.From, in.To
	if in.Source != "" && in.Source != domain.SourceCounter && in.Source != domain.SourcePrescription {
		f["source"] = "harus counter atau prescription"
	}
	if in.Method != "" && in.Method != domain.MethodCash && in.Method != domain.MethodQRIS && in.Method != domain.MethodDebit && in.Method != domain.MethodBPJS && in.Method != domain.MethodVisitBill {
		f["method"] = "metode tidak dikenal"
	}
	if in.State != "" && in.State != domain.StateComplete && in.State != domain.StatePartlyReturned && in.State != domain.StateReturned {
		f["state"] = "harus complete, partly_returned, atau returned"
	}
	if utf8.RuneCountInString(in.Q) > 100 {
		f["q"] = "maksimal 100 karakter"
	}
	q.Q = strings.TrimSpace(in.Q)
	if q.Limit == 0 {
		q.Limit = 30
	}
	if q.Limit < 1 || q.Limit > 100 {
		f["limit"] = "1 sampai 100"
	}
	if in.Cursor != "" {
		parts, ok := decodeCursor(in.Cursor, 2)
		micro, err := strconv.ParseInt(firstOr(parts, ""), 10, 64)
		if !ok || err != nil || !uuidRe.MatchString(parts[1]) {
			f["cursor"] = "tidak valid"
		} else {
			q.CursorAt, q.CursorID = time.UnixMicro(micro).UTC(), parts[1]
		}
	}
	if len(f) > 0 {
		return SalePage{}, &domain.ValidationError{Fields: f}
	}
	rows, tot, err := s.store.ListSales(ctx, who.FacilityID, q)
	if err != nil {
		return SalePage{}, err
	}
	page := SalePage{Rows: rows, Totals: tot}
	if len(rows) > q.Limit {
		page.Rows = rows[:q.Limit]
		last := page.Rows[q.Limit-1]
		page.NextCursor = encodeCursor(strconv.FormatInt(last.At.UnixMicro(), 10), last.ID)
	}
	return page, nil
}

func firstOr(p []string, d string) string {
	if len(p) > 0 {
		return p[0]
	}
	return d
}

// GetSale reads one sale. A prescription sale carries the patient's name: reading it is a medical read and is audited.
func (s *Service) GetSale(ctx context.Context, who authctx.Principal, id string) (domain.Sale, error) {
	if err := s.access(ctx, who, PH, AD, ST, FI); err != nil {
		return domain.Sale{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Sale{}, domain.ErrSaleNotFound
	}
	sale, err := s.store.GetSale(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Sale{}, err
	}
	if sale.Source == domain.SourcePrescription {
		e := audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, Action: "pharmacy.sale_read", Resource: "sale", ResourceID: sale.ID, PatientID: sale.PatientID}
		if err := s.audit.Record(ctx, e); err != nil {
			return domain.Sale{}, err
		}
	}
	return sale, nil
}

// ReturnIn is POST /pharmacy/sales/{id}/returns.
type ReturnIn struct {
	Items     []domain.ReturnLine
	Reason    string
	Restock   bool
	WitnessID string
}

// ReturnResult is a booked return and the sale after it.
type ReturnResult struct {
	Return domain.SaleReturn
	Sale   domain.Sale
}

// CreateReturn returns part or all of a sale. A refund needs a pharmacist (or the admin).
func (s *Service) CreateReturn(ctx context.Context, who authctx.Principal, saleID string, in ReturnIn) (ReturnResult, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return ReturnResult{}, err
	}
	if !uuidRe.MatchString(saleID) {
		return ReturnResult{}, domain.ErrSaleNotFound
	}
	f := map[string]string{}
	reason := strings.TrimSpace(in.Reason)
	if label, ok := domain.ReturnReasons[reason]; ok {
		reason = label
	}
	if n := utf8.RuneCountInString(reason); n < domain.MinReasonRunes || n > domain.MaxReasonRunes {
		f["reason"] = "tulis alasan 3 sampai 100 karakter"
	}
	if len(in.Items) == 0 || len(in.Items) > domain.MaxCartLines {
		f["items"] = "minimal satu baris"
	}
	ids := make([]string, 0, len(in.Items))
	for _, l := range in.Items {
		if l.Qty < 0 || l.Qty > domain.MaxCartQty {
			f["items"] = "jumlah tidak valid"
		}
		if !uuidRe.MatchString(l.ProductID) {
			return ReturnResult{}, domain.ErrItemNotOnSale
		}
		ids = append(ids, l.ProductID)
	}
	if len(f) > 0 {
		return ReturnResult{}, &domain.ValidationError{Fields: f}
	}
	if in.Restock {
		controlled, err := s.store.ControlledIn(ctx, who.FacilityID, ids)
		if err != nil {
			return ReturnResult{}, err
		}
		if len(controlled) > 0 {
			if err := s.checkWitness(ctx, who, in.WitnessID); err != nil {
				return ReturnResult{}, err
			}
		}
	}
	ret, err := s.store.CreateReturn(ctx, who.FacilityID, who.UserID, saleID, domain.ReturnInput{Items: in.Items, Reason: reason, Restock: in.Restock, WitnessID: in.WitnessID})
	if err != nil {
		return ReturnResult{}, err
	}
	// Ids and the restock flag only: no reason text, no amounts of a patient's medicine.
	if err := s.rec(ctx, who, "pharmacy.sale_return", "sale", saleID, map[string]any{"return_id": ret.ID, "restock": ret.Restock}); err != nil {
		return ReturnResult{}, err
	}
	sale, err := s.store.GetSale(ctx, who.FacilityID, saleID)
	if err != nil {
		return ReturnResult{}, err
	}
	return ReturnResult{Return: ret, Sale: sale}, nil
}
