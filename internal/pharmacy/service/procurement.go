package service

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var timeRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// LineIn is a line a client sends; Qty and Cost are the order quantity and the unit cost (or the rep's unit price).
type LineIn struct {
	ProductID string
	Qty       int
	UnitCost  int64
}

// normalizeLines validates the lines. A standard order drops lines with qty 0 (as the client does); a rep order needs qty 1 or more.
func normalizeLines(in []LineIn, rep bool) ([]domain.LineInput, error) {
	f := map[string]string{}
	seen := map[string]bool{}
	out := make([]domain.LineInput, 0, len(in))
	for i, l := range in {
		key := fmt.Sprintf("lines[%d]", i)
		switch {
		case !uuidRe.MatchString(l.ProductID):
			f[key+".product_id"] = "tidak valid"
		case l.Qty < 0 || (rep && l.Qty < 1):
			f[key+".qty"] = "minimal 1"
		case l.UnitCost < 0:
			f[key+".unit_cost"] = "tidak boleh negatif"
		case seen[l.ProductID]:
			f[key+".product_id"] = "produk sudah ada di pesanan"
		}
		if l.Qty == 0 && !rep {
			continue
		}
		seen[l.ProductID] = true
		out = append(out, domain.LineInput{ProductID: l.ProductID, Qty: l.Qty, UnitCost: l.UnitCost})
	}
	if len(out) == 0 {
		f["lines"] = "minimal satu baris dengan jumlah 1 atau lebih"
	}
	if len(f) > 0 {
		return nil, &domain.ValidationError{Fields: f}
	}
	return out, nil
}

// Reorder suggests what to order, grouped by supplier.
func (s *Service) Reorder(ctx context.Context, who authctx.Principal) (domain.Reorder, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return domain.Reorder{}, err
	}
	c, err := s.store.Reorder(ctx, who.FacilityID, s.today())
	if err != nil {
		return domain.Reorder{}, err
	}
	return domain.SuggestReorder(c), nil
}

// POList is GET /pharmacy/purchase-orders.
type POList struct {
	Status, SupplierID, From, To, Q string
	Limit                           int
	Cursor                          string
}

// POPage is a page; Next is "" on the last page.
type POPage struct {
	Orders []domain.PurchaseOrder
	Next   string
}

var poStatuses = map[string]bool{domain.POAwaiting: true, domain.PODraft: true, domain.POSent: true, domain.POPartly: true, domain.POReceived: true, domain.POClosed: true}

// ListOrders returns a page of orders, newest first.
func (s *Service) ListOrders(ctx context.Context, who authctx.Principal, in POList) (POPage, error) {
	if err := s.access(ctx, who, AD, PH, FI, ST); err != nil {
		return POPage{}, err
	}
	f := map[string]string{}
	q := domain.POQuery{SupplierID: in.SupplierID, Q: strings.TrimSpace(in.Q), Limit: in.Limit}
	for _, st := range strings.Split(in.Status, ",") {
		st = strings.TrimSpace(st)
		switch {
		case st == "":
		case poStatuses[st]:
			q.Statuses = append(q.Statuses, st)
		default:
			f["status"] = "status tidak dikenal"
		}
	}
	if in.SupplierID != "" && !uuidRe.MatchString(in.SupplierID) {
		f["supplier_id"] = "tidak valid"
	}
	if in.Limit < 0 || in.Limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	if in.From != "" {
		if d, ok := parseDate(in.From); ok {
			t := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, s.zone)
			q.From = &t
		} else {
			f["from"] = "format YYYY-MM-DD"
		}
	}
	if in.To != "" {
		if d, ok := parseDate(in.To); ok {
			t := time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, s.zone)
			q.To = &t
		} else {
			f["to"] = "format YYYY-MM-DD"
		}
	}
	if in.Cursor != "" {
		parts, ok := decodeCursor(in.Cursor, 2)
		if _, err := time.Parse(time.RFC3339Nano, firstOf(parts)); !ok || err != nil || !uuidRe.MatchString(parts[1]) {
			f["cursor"] = "tidak valid"
		} else {
			q.Cursor = parts[0] + "\x00" + parts[1]
		}
	}
	if len(f) > 0 {
		return POPage{}, &domain.ValidationError{Fields: f}
	}
	if q.Limit == 0 {
		q.Limit = DefaultStockLimit
	}
	rows, err := s.store.ListOrders(ctx, who.FacilityID, q)
	if err != nil {
		return POPage{}, err
	}
	page := POPage{Orders: rows}
	if len(rows) > q.Limit {
		page.Orders = rows[:q.Limit]
		last := rows[q.Limit-1]
		page.Next = encodeCursor(last.CreatedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return page, nil
}

func (s *Service) loadOrder(ctx context.Context, who authctx.Principal, id string) (domain.PurchaseOrder, error) {
	if !uuidRe.MatchString(id) {
		return domain.PurchaseOrder{}, domain.ErrPONotFound
	}
	return s.store.GetOrder(ctx, who.FacilityID, id)
}

// GetOrder returns one order.
func (s *Service) GetOrder(ctx context.Context, who authctx.Principal, id string) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, AD, PH, FI, ST); err != nil {
		return domain.PurchaseOrder{}, err
	}
	return s.loadOrder(ctx, who, id)
}

func (s *Service) poRec(ctx context.Context, who authctx.Principal, action string, o domain.PurchaseOrder) error {
	return s.rec(ctx, who, action, "purchase_order", o.ID, map[string]any{"number": o.Number, "supplier_id": o.SupplierID, "total": o.Total()})
}

// CreateOrder creates a draft order (pharmacist, admin).
func (s *Service) CreateOrder(ctx context.Context, who authctx.Principal, supplierID string, lines []LineIn) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !uuidRe.MatchString(supplierID) {
		return domain.PurchaseOrder{}, domain.ErrSupplierNotFound
	}
	ls, err := normalizeLines(lines, false)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	o, err := s.store.CreateOrder(ctx, who.FacilityID, who.UserID, domain.NewOrder{SupplierID: supplierID, Kind: domain.KindStandard, Status: domain.PODraft, Lines: ls})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "po.create", o)
}

// UpdateOrderLines replaces the lines of a draft order (or of an awaiting rep order).
func (s *Service) UpdateOrderLines(ctx context.Context, who authctx.Principal, id string, lines []LineIn) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.PurchaseOrder{}, domain.ErrPONotFound
	}
	cur, err := s.store.GetOrder(ctx, who.FacilityID, id)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	ls, err := normalizeLines(lines, cur.Kind == domain.KindRep)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	o, err := s.store.ReplaceLines(ctx, who.FacilityID, id, ls)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "po.update", o)
}

// DeleteOrder removes a draft order.
func (s *Service) DeleteOrder(ctx context.Context, who authctx.Principal, id string) error {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return err
	}
	o, err := s.loadOrder(ctx, who, id)
	if err != nil {
		return err
	}
	if err := s.store.DeleteDraft(ctx, who.FacilityID, id); err != nil {
		return err
	}
	return s.poRec(ctx, who, "po.delete", o)
}

// SentOrder is a sent order with the WhatsApp message to send by hand.
type SentOrder struct {
	Order domain.PurchaseOrder
	URL   string
	Text  string
}

// WhatsAppText is the message of an order. The pharmacist sends it from their own phone; nothing is sent automatically.
func WhatsAppText(o domain.PurchaseOrder) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Pesanan %s\n", o.Number)
	for i, l := range o.Lines {
		name := l.Name
		if l.Strength != "" {
			name += " " + l.Strength
		}
		fmt.Fprintf(&b, "%d. %s x %d %s\n", i+1, name, l.Qty, l.Unit)
	}
	fmt.Fprintf(&b, "Total sekitar %s. Mohon konfirmasi stok dan hari pengiriman.", domain.FormatRupiah(o.Total()))
	return b.String()
}

// WhatsAppURL is the wa.me link carrying the text.
func WhatsAppURL(number, text string) string {
	return "https://wa.me/" + number + "?text=" + strings.ReplaceAll(url.QueryEscape(text), "+", "%20")
}

// SendOrder marks a draft as sent and builds the WhatsApp message.
func (s *Service) SendOrder(ctx context.Context, who authctx.Principal, id string) (SentOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return SentOrder{}, err
	}
	cur, err := s.loadOrder(ctx, who, id)
	if err != nil {
		return SentOrder{}, err
	}
	if !domain.Transitions[domain.ActSend].Allows(cur.Status) {
		return SentOrder{}, &domain.InvalidTransitionError{From: cur.Status, To: domain.POSent}
	}
	if n := unsigned(cur); cur.Kind == domain.KindControlled && n > 0 {
		return SentOrder{}, &domain.FormsUnsignedError{Unsigned: n}
	}
	if cur.SupplierWA == "" {
		return SentOrder{}, domain.ErrWhatsAppMissing
	}
	o, err := s.store.Move(ctx, who.FacilityID, id, domain.ActSend, domain.Change{SetSentAt: true})
	if err != nil {
		return SentOrder{}, err
	}
	if err := s.poRec(ctx, who, "po.send", o); err != nil {
		return SentOrder{}, err
	}
	text := WhatsAppText(o)
	return SentOrder{Order: o, Text: text, URL: WhatsAppURL(o.SupplierWA, text)}, nil
}

func reasonAtLeast(v string, n int, field string) (string, error) {
	v = strings.TrimSpace(v)
	if utf8.RuneCountInString(v) < n || utf8.RuneCountInString(v) > 200 {
		return "", &domain.ValidationError{Fields: map[string]string{field: fmt.Sprintf("%d sampai 200 karakter", n)}}
	}
	return v, nil
}

// CloseOrder closes a sent or partly received order; open lines without a note get the reason.
func (s *Service) CloseOrder(ctx context.Context, who authctx.Principal, id, reason string) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.PurchaseOrder{}, domain.ErrPONotFound
	}
	reason, err := reasonAtLeast(reason, 3, "reason")
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	o, err := s.store.Move(ctx, who.FacilityID, id, domain.ActClose, domain.Change{SetClosed: true, Note: reason, NoteOpen: true})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "po.close", o)
}

// DeclineOrder records that the supplier declined: the order closes with each open line noted.
func (s *Service) DeclineOrder(ctx context.Context, who authctx.Principal, id, text string) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.PurchaseOrder{}, domain.ErrPONotFound
	}
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > 120 {
		text = string(r[:120])
	}
	o, err := s.store.Move(ctx, who.FacilityID, id, domain.ActDecline, domain.Change{SetClosed: true, Note: "Supplier declined: " + text, NoteOpen: true})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "po.decline", o)
}

// ReplyLineIn is one line of the supplier's reply.
type ReplyLineIn struct {
	ProductID string
	CanSupply int
	Price     *int64
	Note      string
}

// ReplyIn is the body of POST /pharmacy/purchase-orders/{id}/reply.
type ReplyIn struct {
	Lines        []ReplyLineIn
	DeliveryDate string
	DeliveryTime string
	Courier      string
	Text         string
}

// RecordReply stores the reviewed supplier reply on a sent order.
func (s *Service) RecordReply(ctx context.Context, who authctx.Principal, id string, in ReplyIn) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	cur, err := s.loadOrder(ctx, who, id)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !domain.Transitions[domain.ActReply].Allows(cur.Status) {
		return domain.PurchaseOrder{}, &domain.InvalidTransitionError{From: cur.Status, To: domain.ActReply}
	}
	f := map[string]string{}
	ordered := map[string]int{}
	for _, l := range cur.Lines {
		ordered[l.ProductID] = l.Qty
	}
	supplies := false
	reply := domain.Reply{Courier: strings.TrimSpace(in.Courier), Text: strings.TrimSpace(in.Text), At: s.now().UTC(), ByUserID: who.UserID}
	for i, l := range in.Lines {
		qty, on := ordered[l.ProductID]
		switch {
		case !on:
			return domain.PurchaseOrder{}, domain.ErrReplyLineNotOnOrder
		case l.CanSupply > qty:
			return domain.PurchaseOrder{}, domain.ErrReplyExceedsOrder
		case l.CanSupply < 0:
			f[fmt.Sprintf("lines[%d].can_supply", i)] = "tidak boleh negatif"
		case l.Price != nil && *l.Price < 0:
			f[fmt.Sprintf("lines[%d].price", i)] = "tidak boleh negatif"
		}
		if l.CanSupply > 0 {
			supplies = true
		}
		reply.Lines = append(reply.Lines, domain.ReplyLine{ProductID: l.ProductID, CanSupply: l.CanSupply, Price: l.Price, Note: strings.TrimSpace(l.Note)})
	}
	if in.DeliveryDate != "" {
		if d, ok := parseDate(in.DeliveryDate); !ok || d.Format("2006-01-02") < s.today() {
			f["delivery_date"] = "format YYYY-MM-DD, tidak boleh di masa lalu"
		}
		reply.DeliveryDate = in.DeliveryDate
	}
	if in.DeliveryTime != "" {
		if !timeRe.MatchString(in.DeliveryTime) {
			f["delivery_time"] = "format HH:MM"
		}
		reply.DeliveryTime = in.DeliveryTime
	}
	if n := utf8.RuneCountInString(reply.Text); (n < 2 && !supplies) || n > 2000 {
		f["text"] = "minimal 2 karakter bila tidak ada jumlah yang bisa dipenuhi, maksimal 2000"
	}
	if len(f) > 0 {
		return domain.PurchaseOrder{}, &domain.ValidationError{Fields: f}
	}
	o, err := s.store.SaveReply(ctx, who.FacilityID, id, reply, domain.ReplyKindOf(cur.Lines, reply.Lines))
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "po.reply", o)
}

// RepIn is the body of POST /pharmacy/rep-orders.
type RepIn struct {
	SupplierID                  string
	Name, Phone, Delivery, Note string
	Lines                       []LineIn
}

// CreateRepOrder enters an order taken from a sales rep; it waits for the pharmacist's approval.
func (s *Service) CreateRepOrder(ctx context.Context, who authctx.Principal, in RepIn) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD, ST); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !uuidRe.MatchString(in.SupplierID) {
		return domain.PurchaseOrder{}, domain.ErrSupplierNotFound
	}
	name := strings.TrimSpace(in.Name)
	if utf8.RuneCountInString(name) < 2 || utf8.RuneCountInString(name) > 120 {
		return domain.PurchaseOrder{}, &domain.ValidationError{Fields: map[string]string{"rep.name": "minimal 2 karakter"}}
	}
	ls, err := normalizeLines(in.Lines, true)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	rep := &domain.Rep{Name: name, Phone: strings.TrimSpace(in.Phone), Delivery: strings.TrimSpace(in.Delivery), Note: strings.TrimSpace(in.Note)}
	o, err := s.store.CreateOrder(ctx, who.FacilityID, who.UserID, domain.NewOrder{SupplierID: in.SupplierID, Kind: domain.KindRep, Status: domain.POAwaiting, Lines: ls, Rep: rep})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "rep.create", o)
}

func (s *Service) loadRep(ctx context.Context, who authctx.Principal, id string) (domain.PurchaseOrder, error) {
	o, err := s.loadOrder(ctx, who, id)
	if err != nil {
		return o, err
	}
	if o.Kind != domain.KindRep {
		return domain.PurchaseOrder{}, domain.ErrPONotFound
	}
	return o, nil
}

// ReviewLine is the price check of one rep order line.
type ReviewLine struct {
	ProductID string
	LastPrice *int64
	Tag       string // usual, up, down or new
	Pct       *float64
	ColdBox   bool
}

// Check is one line of the review checklist.
type Check struct {
	ID, Title, Detail string
	OK                bool
}

// Review is the pharmacist's checklist for a rep order.
type Review struct {
	Lines                     []ReviewLine
	Subtotal, Discount, Total int64
	Checks                    []Check
	Clear                     bool
}

// ReviewRepOrder computes the checks the pharmacist looks at before approving a rep order.
func (s *Service) ReviewRepOrder(ctx context.Context, who authctx.Principal, id string) (Review, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return Review{}, err
	}
	o, err := s.loadRep(ctx, who, id)
	if err != nil {
		return Review{}, err
	}
	ids := make([]string, len(o.Lines))
	for i, l := range o.Lines {
		ids[i] = l.ProductID
	}
	last, err := s.store.LastPrices(ctx, who.FacilityID, o.ID, ids)
	if err != nil {
		return Review{}, err
	}
	groups, err := s.store.ProductGroups(ctx, who.FacilityID, ids)
	if err != nil {
		return Review{}, err
	}
	sup, err := s.store.GetSupplier(ctx, who.FacilityID, o.SupplierID)
	if err != nil {
		return Review{}, err
	}
	owed, err := s.store.SupplierOwed(ctx, who.FacilityID, o.SupplierID)
	if err != nil {
		return Review{}, err
	}
	open, err := s.store.OpenOrdersTotal(ctx, who.FacilityID, o.SupplierID, o.ID)
	if err != nil {
		return Review{}, err
	}
	r := Review{Subtotal: o.Subtotal(), Discount: o.Discount, Total: o.Total()}
	var ups []string
	for _, l := range o.Lines {
		rl := ReviewLine{ProductID: l.ProductID, Tag: "new", ColdBox: strings.Contains(strings.ToLower(groups[l.ProductID]), "cold")}
		if lp, ok := last[l.ProductID]; ok && lp > 0 {
			v := lp
			rl.LastPrice = &v
			pct := math.Round(float64(l.UnitCost-lp)/float64(lp)*1000) / 10
			rl.Pct = &pct
			switch {
			case l.UnitCost > lp:
				rl.Tag = "up"
				ups = append(ups, fmt.Sprintf("%s: +%g%%", l.Name, pct))
			case l.UnitCost < lp:
				rl.Tag = "down"
			default:
				rl.Tag = "usual"
			}
		}
		r.Lines = append(r.Lines, rl)
	}
	prices := Check{ID: "prices", OK: len(ups) == 0, Title: "Harga sama atau lebih rendah dari yang terakhir", Detail: "Tidak ada kenaikan harga."}
	if len(ups) > 0 {
		prices.Title, prices.Detail = fmt.Sprintf("%d harga di atas harga terakhir", len(ups)), strings.Join(ups, "; ")
	}
	credit := Check{ID: "credit", OK: true, Title: "Dalam batas kredit", Detail: "Batas kredit pemasok tidak diatur."}
	if sup.CreditLimit > 0 {
		after := owed + open + r.Total
		credit.OK = after <= sup.CreditLimit
		credit.Detail = fmt.Sprintf("%s dari %s setelah pesanan ini.", domain.FormatRupiah(after), domain.FormatRupiah(sup.CreditLimit))
		if !credit.OK {
			credit.Title = "Melebihi batas kredit"
		}
	}
	verified := Check{ID: "verified", OK: sup.Verified, Title: sup.Name + " adalah pemasok terverifikasi", Detail: "Ditandai terverifikasi pada data pemasok."}
	if !sup.Verified {
		verified.Title, verified.Detail = sup.Name+" belum terverifikasi", "Belum ditandai terverifikasi pada data pemasok."
	}
	r.Checks = []Check{prices, credit, verified}
	if o.Rep != nil && o.Rep.Note != "" {
		r.Checks = append(r.Checks, Check{ID: "note", OK: false, Title: "Sales menitipkan catatan", Detail: o.Rep.Note})
	}
	r.Clear = true
	for _, c := range r.Checks {
		r.Clear = r.Clear && c.OK
	}
	return r, nil
}

// ConfirmRepOrder approves a rep order with the pharmacist's PIN (pharmacist only: counter staff enter, the pharmacist approves).
func (s *Service) ConfirmRepOrder(ctx context.Context, who authctx.Principal, id, pin string) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH); err != nil {
		return domain.PurchaseOrder{}, err
	}
	cur, err := s.loadRep(ctx, who, id)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !domain.Transitions[domain.ActConfirm].Allows(cur.Status) {
		return domain.PurchaseOrder{}, &domain.InvalidTransitionError{From: cur.Status, To: domain.POSent}
	}
	if err := s.checkPin(ctx, who, pin); err != nil {
		return domain.PurchaseOrder{}, err
	}
	o, err := s.store.Move(ctx, who.FacilityID, id, domain.ActConfirm, domain.Change{SetSentAt: true})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "rep.confirm", o)
}

// RejectRepOrder rejects a rep order; every line is noted with the reason.
func (s *Service) RejectRepOrder(ctx context.Context, who authctx.Principal, id, reason string) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if _, err := s.loadRep(ctx, who, id); err != nil {
		return domain.PurchaseOrder{}, err
	}
	reason, err := reasonAtLeast(reason, 3, "reason")
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	o, err := s.store.Move(ctx, who.FacilityID, id, domain.ActReject, domain.Change{SetClosed: true, Note: "Rejected: " + reason, NoteAll: true})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "rep.reject", o)
}
