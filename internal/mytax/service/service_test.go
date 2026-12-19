package service_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
	"github.com/sangmul/medikmu-backend/internal/mytax/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type fakeStore struct{ rows map[string]domain.Record }

func key(u string, y int) string { return u + "|" + string(rune('0'+y%10)) + string(rune('0'+y/10%10)) }

func (f *fakeStore) Get(_ context.Context, u string, y int) (domain.Record, bool, error) {
	r, ok := f.rows[key(u, y)]
	return r, ok, nil
}
func (f *fakeStore) Save(_ context.Context, u string, y, expected int, sealed []byte, at time.Time) (domain.Record, error) {
	if f.rows == nil {
		f.rows = map[string]domain.Record{}
	}
	cur, ok := f.rows[key(u, y)]
	if (!ok && expected != 0) || (ok && cur.Version != expected) {
		return domain.Record{}, domain.ErrVersionConflict
	}
	cur.Sealed, cur.Version, cur.UpdatedAt = sealed, expected+1, at
	f.rows[key(u, y)] = cur
	return cur, nil
}
func (f *fakeStore) Handover(_ context.Context, u string, y int, on time.Time) error {
	r, ok := f.rows[key(u, y)]
	if !ok {
		return domain.ErrNotFound
	}
	r.HandedOverAt = &on
	f.rows[key(u, y)] = r
	return nil
}

type fakeDir struct {
	members map[string][]domain.Membership
	taxID   string
}

func (d fakeDir) Memberships(_ context.Context, u string) ([]domain.Membership, error) {
	return d.members[u], nil
}
func (d fakeDir) Name(context.Context, string) (string, error)  { return "dr. Anindya", nil }
func (d fakeDir) TaxID(context.Context, string) (string, error) { return d.taxID, nil }

type fakeBooks struct {
	by    map[string]domain.Honor // by facility
	calls []int                   // through months asked
}

func (b *fakeBooks) Honor(_ context.Context, fac, _ string, _, through int) (domain.Honor, error) {
	b.calls = append(b.calls, through)
	return b.by[fac], nil
}

type rec struct{ actions []string }

func (r *rec) Record(_ context.Context, e audit.Entry) error {
	r.actions = append(r.actions, e.Action)
	return nil
}

var (
	now  = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC) // 17:00 WIB
	key1 = bytes.Repeat([]byte{3}, 32)
	doc1 = authctx.Principal{UserID: "u1", FacilityID: "f1", Role: "doctor"}
	doc2 = authctx.Principal{UserID: "u2", FacilityID: "f1", Role: "doctor"}
)

func setup(opts ...service.Option) (*service.Service, *fakeStore, *fakeBooks, *rec, *fakeDir) {
	st, b, r := &fakeStore{}, &fakeBooks{by: map[string]domain.Honor{"f1": {Fee: 58_400_000, Held: 1_460_000, RateBP: 250}}}, &rec{}
	d := &fakeDir{members: map[string][]domain.Membership{
		"u1": {{FacilityID: "f1", Role: "doctor", Kind: "clinic"}},
		"u2": {{FacilityID: "f1", Role: "doctor", Kind: "clinic"}},
		"u3": {{FacilityID: "f1", Role: "admin", Kind: "clinic"}},
		"u4": {{FacilityID: "f2", Role: "admin", Kind: "solo_doctor"}},
	}}
	o := append([]service.Option{service.WithKey(key1), service.WithClock(func() time.Time { return now })}, opts...)
	return service.New(st, d, b, r, o...), st, b, r, d
}

func ptr[T any](v T) *T { return &v }

// sample is the worksheet of the issue's example: salary 96 M counted, interest not counted, married with one dependant.
func sample() domain.Worksheet {
	ws := service.Empty()
	ws.Income = []domain.IncomeItem{
		{ID: "i1", Section: "salary", Label: "Salary at RSU Harapan Medika", Amount: 96_000_000, Counted: true, DocNeeded: ptr("Slip 1721-A1")},
		{ID: "i2", Section: "rent", Label: "Bank interest", Amount: 1_200_000},
	}
	ws.Assets = []domain.AssetItem{{ID: "a1", Section: "cash", Label: "BCA savings", Amount: 85_000_000}, {ID: "a2", Section: "vehicle", Label: "Toyota Avanza 2019", Amount: 150_000_000}}
	ws.Debts = []domain.DebtItem{{ID: "d1", Label: "Home loan", Amount: 320_000_000, Check: true}}
	ws.Family = domain.Family{Marital: "married", TaxID: "3174010101800001", Spouse: "Rahmat Hidayat", SpouseReturn: "separate", Bank: "BCA ending 4821", MainSource: "Doctor's practice",
		Dependants: []domain.Dependant{{ID: "p1", Name: "Alya Putri", Relation: "child", Born: "2018-03-12", NoIncome: true, Counts: true}}}
	ws.Instalments = domain.Instalments{Label: "PPh 25 instalments", Amount: 6_000_000}
	ws.LastYearAssets = ptr(int64(241_000_000))
	ws.Documents = map[string]string{"i1": "Bukti potong 1721-A1 no. 00123, blue folder"}
	ws.Done = map[string]bool{"income": true, "assets": true}
	ws.Rules.Sources = map[string]string{"rates": "UU HPP art. 17 (checked 2026-10-02)"}
	return ws
}

func TestCalculateIssueExample(t *testing.T) {
	ws := sample()
	c := service.Calculate(58_400_000+96_000_000, ws, 1_460_000)
	u := service.UntaxedFor(ws.Family, ws.Rules)
	if u.Status != "K/1" || u.You != 54_000_000 || u.Married != 4_500_000 || u.Dependants != 4_500_000 || u.DependantCount != 1 || u.Total != 63_000_000 {
		t.Errorf("untaxed: %+v", u)
	}
	if c.Income != 154_400_000 || c.Deductions != 6_000_000 || c.Net != 148_400_000 || c.Untaxed != 63_000_000 || c.Taxable != 85_400_000 {
		t.Errorf("figures: %+v", c)
	}
	if len(c.Lines) != 2 || c.Lines[0] != (service.Line{Label: "First Rp 60.000.000", Base: 60_000_000, Rate: 5, Tax: 3_000_000}) ||
		c.Lines[1] != (service.Line{Label: "Next Rp 190.000.000", Base: 25_400_000, Rate: 15, Tax: 3_810_000}) {
		t.Errorf("lines: %+v", c.Lines)
	}
	if c.Tax != 6_810_000 || c.HeldByClinic != 1_460_000 || c.PaidByYou != 6_000_000 || c.Covered != 7_460_000 || c.Due != -650_000 {
		t.Errorf("settlement (a refund to claim): %+v", c)
	}
}

func TestLayersAndUntaxed(t *testing.T) {
	r := service.DefaultRules()
	for _, c := range []struct {
		name    string
		taxable int64
		tax     int64
		lines   int
	}{
		{"nothing", 0, 0, 0},
		{"one rupiah", 1, 0, 1}, // 0.05 rounds down
		{"ten rupiah rounds half up", 10, 1, 1},
		{"exactly the first layer", 60_000_000, 3_000_000, 1},
		{"one over the first layer", 60_000_001, 3_000_000, 2}, // 0.15 rounds down
		{"into the third", 300_000_000, 3_000_000 + 28_500_000 + 12_500_000, 3},
		{"into the top layer", 6_000_000_000, 3_000_000 + 28_500_000 + 62_500_000 + 1_350_000_000 + 350_000_000, 5},
	} {
		lines := service.LayersOf(c.taxable, r.Layers)
		var tax int64
		for _, l := range lines {
			tax += l.Tax
		}
		if tax != c.tax || len(lines) != c.lines {
			t.Errorf("%s: tax %d (%d lines), want %d (%d): %+v", c.name, tax, len(lines), c.tax, c.lines, lines)
		}
	}
	if l := service.LayersOf(6_000_000_000, r.Layers); l[4].Label != "The rest" || l[4].Base != 1_000_000_000 || l[1].Label != "Next Rp 190.000.000" {
		t.Errorf("labels: %+v", l)
	}
	// A decimal rate: 2.5 % of 1 000 000 is 25 000.
	if l := service.LayersOf(1_000_000, []domain.Layer{{Rate: 2.5}}); l[0].Tax != 25_000 || l[0].Label != "First Rp 1.000.000" {
		t.Errorf("decimal rate: %+v", l)
	}

	deps := func(n int, counts bool) []domain.Dependant {
		var out []domain.Dependant
		for i := 0; i < n; i++ {
			out = append(out, domain.Dependant{ID: string(rune('a' + i)), Name: "X", Counts: counts})
		}
		return out
	}
	for _, c := range []struct {
		name   string
		family domain.Family
		status string
		total  int64
	}{
		{"single", domain.Family{Marital: "single"}, "TK/0", 54_000_000},
		{"married, none", domain.Family{Marital: "married"}, "K/0", 58_500_000},
		{"single with two", domain.Family{Marital: "single", Dependants: deps(2, true)}, "TK/2", 63_000_000},
		{"capped at three", domain.Family{Marital: "married", Dependants: deps(5, true)}, "K/3", 54_000_000 + 4_500_000 + 3*4_500_000},
		{"not counted", domain.Family{Marital: "single", Dependants: deps(2, false)}, "TK/0", 54_000_000},
	} {
		if u := service.UntaxedFor(c.family, r); u.Status != c.status || u.Total != c.total {
			t.Errorf("%s: %+v", c.name, u)
		}
	}
	// Deductions never exceed the income, and taxable never goes below zero.
	ws := service.Empty()
	if c := service.Calculate(2_000_000, ws, 0); c.Deductions != 2_000_000 || c.Net != 0 || c.Taxable != 0 || c.Tax != 0 || c.Due != 0 || len(c.Lines) != 0 {
		t.Errorf("small income: %+v", c)
	}
	ws.Instalments.Amount = 500_000
	if c := service.Calculate(2_000_000, ws, 100_000); c.Due != -600_000 {
		t.Errorf("refund of everything paid: %+v", c)
	}
	// Tax to pay: income 200 M, single, no payments.
	if c := service.Calculate(200_000_000, service.Empty(), 0); c.Taxable != 140_000_000 || c.Tax != 3_000_000+12_000_000 || c.Due != 15_000_000 {
		t.Errorf("tax to pay: %+v", c)
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]struct {
		mut  func(ws *domain.Worksheet)
		path string
	}{
		"negative amount":      {func(w *domain.Worksheet) { w.Income[0].Amount = -1 }, "income[0].amount"},
		"huge amount":          {func(w *domain.Worksheet) { w.Assets[1].Amount = 20_000_000_000_000 }, "assets[1].amount"},
		"short label":          {func(w *domain.Worksheet) { w.Debts[0].Label = " a " }, "debts[0].label"},
		"bad section":          {func(w *domain.Worksheet) { w.Income[1].Section = "gift" }, "income[1].section"},
		"asset section":        {func(w *domain.Worksheet) { w.Assets[0].Section = "salary" }, "assets[0].section"},
		"duplicate id":         {func(w *domain.Worksheet) { w.Income[1].ID = "i1" }, "income[1].id"},
		"empty id":             {func(w *domain.Worksheet) { w.Debts[0].ID = "" }, "debts[0].id"},
		"married without name": {func(w *domain.Worksheet) { w.Family.Spouse = " " }, "family.spouse"},
		"bad marital":          {func(w *domain.Worksheet) { w.Family.Marital = "divorced" }, "family.marital"},
		"bad return":           {func(w *domain.Worksheet) { w.Family.SpouseReturn = "x" }, "family.spouse_return"},
		"short tax id":         {func(w *domain.Worksheet) { w.Family.TaxID = "12345" }, "family.tax_id"},
		"account number":       {func(w *domain.Worksheet) { w.Family.Bank = "BCA 1234 5678 90" }, "family.bank"},
		"dashed account":       {func(w *domain.Worksheet) { w.Family.Bank = "BCA 123-456-789" }, "family.bank"},
		"nameless dependant":   {func(w *domain.Worksheet) { w.Family.Dependants[0].Name = "" }, "family.dependants[0].name"},
		"bad birth date":       {func(w *domain.Worksheet) { w.Family.Dependants[0].Born = "2018-13-45" }, "family.dependants[0].born"},
		"negative instalment":  {func(w *domain.Worksheet) { w.Instalments.Amount = -5 }, "instalments.amount"},
		"unknown step":         {func(w *domain.Worksheet) { w.Done["filing"] = true }, "done.filing"},
		"long note":            {func(w *domain.Worksheet) { w.AssetNote = strings.Repeat("x", 2001) }, "asset_note"},
		"no layers":            {func(w *domain.Worksheet) { w.Rules.Layers = nil }, "rules.layers"},
		"layers not growing":   {func(w *domain.Worksheet) { w.Rules.Layers[1].UpTo = ptr(int64(60_000_000)) }, "rules.layers"},
		"limit in the middle":  {func(w *domain.Worksheet) { w.Rules.Layers[1].UpTo = nil }, "rules.layers"},
		"last has a limit":     {func(w *domain.Worksheet) { w.Rules.Layers[4].UpTo = ptr(int64(9_000_000_000)) }, "rules.layers"},
		"rate over 100":        {func(w *domain.Worksheet) { w.Rules.Layers[0].Rate = 101 }, "rules.layers"},
		"rate negative":        {func(w *domain.Worksheet) { w.Rules.Layers[0].Rate = -1 }, "rules.layers"},
		"rate three decimals":  {func(w *domain.Worksheet) { w.Rules.Layers[0].Rate = 2.555 }, "rules.layers"},
		"negative deductions":  {func(w *domain.Worksheet) { w.Rules.Deductions = -1 }, "rules.deductions"},
		"too many dependants":  {func(w *domain.Worksheet) { w.Rules.MaxDependants = 11 }, "rules.max_dependants"},
		"unknown source":       {func(w *domain.Worksheet) { w.Rules.Sources["tax"] = "x" }, "rules.sources.tax"},
		"bad document key":     {func(w *domain.Worksheet) { w.Documents["bad key!"] = "x" }, "documents.bad key!"},
		"too many items": {func(w *domain.Worksheet) {
			for i := 0; i < 201; i++ {
				w.Debts = append(w.Debts, domain.DebtItem{ID: "x" + strings.Repeat("a", i%5) + string(rune('A'+i%26)) + string(rune('a'+i/26)), Label: "Loan", Amount: 1})
			}
		}, "debts"},
	}
	for name, c := range cases {
		ws := sample()
		c.mut(&ws)
		_, err := service.Normalize(ws)
		if err == nil || err.Fields[c.path] == "" {
			t.Errorf("%s: want a problem at %s, got %v", name, c.path, err)
		}
	}
	clean := sample()
	clean.Income[0].Label = "  Salary  "
	clean.Family.TaxID = "3174.0101.0180.0001"
	clean.Income[1].DocNeeded = ptr("  ")
	out, err := service.Normalize(clean)
	if err != nil || out.Income[0].Label != "Salary" || out.Family.TaxID != "3174010101800001" || out.Income[1].DocNeeded != nil {
		t.Errorf("clean: %v %+v", err, out)
	}
	// Single needs no spouse, and a nil list or map is fine.
	single := service.Empty()
	single.Income, single.Documents = nil, nil
	if out, err := service.Normalize(single); err != nil || out.Income == nil || out.Documents == nil {
		t.Errorf("empty worksheet: %v", err)
	}
}

func TestAccessAndIsolation(t *testing.T) {
	s, st, _, r, _ := setup()
	ctx := context.Background()
	for name, p := range map[string]authctx.Principal{
		"staff":        {UserID: "u5", FacilityID: "f1", Role: "staff"},
		"finance":      {UserID: "u6", FacilityID: "f1", Role: "finance"},
		"clinic admin": {UserID: "u3", FacilityID: "f1", Role: "admin"},
		"no facility":  {UserID: "u1", Role: "doctor"},
		"admin of solo, but acting in another facility": {UserID: "u4", FacilityID: "f1", Role: "admin"},
	} {
		if _, err := s.Get(ctx, p, 0); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s reads: %v", name, err)
		}
		if _, err := s.Put(ctx, p, 0, 0, sample()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s writes: %v", name, err)
		}
	}
	solo := authctx.Principal{UserID: "u4", FacilityID: "f2", Role: "admin"}
	if _, err := s.Get(ctx, solo, 0); err != nil {
		t.Errorf("admin of a solo-doctor facility: %v", err)
	}

	// Two doctors of one facility never see each other's worksheet.
	w1 := sample()
	w2 := service.Empty()
	w2.Income = []domain.IncomeItem{{ID: "z1", Section: "freelance", Label: "Seminar fees", Amount: 5_000_000, Counted: true}}
	if _, err := s.Put(ctx, doc1, 0, 0, w1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, doc2, 0, 0, w2); err != nil {
		t.Fatal(err)
	}
	v1, _ := s.Get(ctx, doc1, 0)
	v2, _ := s.Get(ctx, doc2, 0)
	if len(v1.Worksheet.Income) != 2 || v1.Worksheet.Income[0].ID != "i1" || len(v2.Worksheet.Income) != 1 || v2.Worksheet.Income[0].ID != "z1" {
		t.Errorf("each sees their own: %+v / %+v", v1.Worksheet.Income, v2.Worksheet.Income)
	}
	c2, _ := s.Calculation(ctx, doc2, 0)
	if c2.Calculation.Income != 58_400_000+5_000_000 {
		t.Errorf("calculation is the caller's: %+v", c2.Calculation)
	}
	// Stored sealed: no label or amount in clear, and a copy under another user or year does not open.
	for k, rec := range st.rows {
		if bytes.Contains(rec.Sealed, []byte("Salary")) || bytes.Contains(rec.Sealed, []byte("96000000")) || bytes.Contains(rec.Sealed, []byte("3174")) {
			t.Errorf("%s is not sealed", k)
		}
	}
	st.rows[key("u2", 26)] = st.rows[key("u1", 26)]
	if _, err := s.Get(ctx, doc2, 0); err == nil {
		t.Error("a worksheet copied to another user must not open")
	}
	st.rows[key("u2", 26)], st.rows[key("u1", 25)] = st.rows[key("u2", 26)], st.rows[key("u1", 26)]
	if _, err := s.Get(ctx, doc1, 2025); err == nil {
		t.Error("a worksheet copied to another year must not open")
	}
	for _, a := range r.actions {
		if !strings.HasPrefix(a, "mytax.") {
			t.Errorf("unexpected audit action %q", a)
		}
	}
}

func TestVersionsAndKey(t *testing.T) {
	s, _, _, r, _ := setup()
	ctx := context.Background()
	v, err := s.Get(ctx, doc1, 0)
	if err != nil || v.Version != 0 || v.UpdatedAt != nil || v.Year != 2026 || len(v.Worksheet.Income) != 0 || v.Worksheet.Family.Marital != "single" ||
		v.Worksheet.Rules.Layers == nil || len(Verifieds(v)) != 0 {
		t.Fatalf("defaults: %v %+v", err, v)
	}
	if v, err := s.Put(ctx, doc1, 0, 0, sample()); err != nil || v.Version != 1 || v.UpdatedAt == nil {
		t.Fatalf("first save: %v %+v", err, v)
	}
	if _, err := s.Put(ctx, doc1, 0, 0, sample()); !errors.Is(err, domain.ErrVersionConflict) {
		t.Errorf("a second first-save: %v", err)
	}
	if v, err := s.Put(ctx, doc1, 0, 1, sample()); err != nil || v.Version != 2 {
		t.Errorf("update: %v %+v", err, v)
	}
	if _, err := s.Put(ctx, doc1, 0, 1, sample()); !errors.Is(err, domain.ErrVersionConflict) {
		t.Errorf("stale version: %v", err)
	}
	if _, err := s.Put(ctx, doc1, 0, 7, sample()); !errors.Is(err, domain.ErrVersionConflict) {
		t.Errorf("future version: %v", err)
	}
	if _, err := s.Put(ctx, doc1, 0, -1, sample()); err == nil {
		t.Error("negative version")
	}
	bad := sample()
	bad.Income[0].Amount = -1
	_, err = s.Put(ctx, doc1, 0, 2, bad)
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || ve.Fields["income[0].amount"] == "" {
		t.Errorf("invalid: %v", err)
	}
	if got := strings.Join(r.actions, ","); got != "mytax.update,mytax.update" {
		t.Errorf("audit rows (the failed and the conflicting writes leave none): %s", got)
	}
	// Years: another year is its own worksheet; out of range is refused.
	if v, _ := s.Get(ctx, doc1, 2025); v.Version != 0 || v.Year != 2025 {
		t.Errorf("another year: %+v", v)
	}
	for _, y := range []int{1999, 2028} {
		if _, err := s.Get(ctx, doc1, y); err == nil {
			t.Errorf("year %d", y)
		}
	}
	// No key: nothing is stored.
	s2, _, _, _, _ := setup(service.WithKey(nil))
	if _, err := s2.Put(ctx, doc1, 0, 0, sample()); !errors.Is(err, domain.ErrNoEncryptionKey) {
		t.Errorf("without a key: %v", err)
	}
}

// Verifieds returns the verified rule groups of a view.
func Verifieds(v service.View) []string {
	var out []string
	for k, ok := range service.Verified(v.Worksheet.Rules) {
		if ok {
			out = append(out, k)
		}
	}
	return out
}

func TestCalculationFromTheBooks(t *testing.T) {
	s, _, b, _, d := setup()
	ctx := context.Background()
	if _, err := s.Put(ctx, doc1, 0, 0, sample()); err != nil {
		t.Fatal(err)
	}
	res, err := s.Calculation(ctx, doc1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Honor.Fee != 58_400_000 || res.Honor.Held != 1_460_000 || res.Honor.Rate != 2.5 || res.Honor.To != "2026-11-29" || res.Calculation.Due != -650_000 {
		t.Errorf("honor %+v due %d", res.Honor, res.Calculation.Due)
	}
	if len(b.calls) != 1 || b.calls[0] != 11 {
		t.Errorf("fees are read through November: %v", b.calls)
	}
	if v := res.Verified; !v["rates"] || v["income"] || v["valuation"] || v["debts"] || v["untaxed"] || v["dependants"] {
		t.Errorf("verified mirrors the sources: %v", v)
	}
	if len(res.Missing) != 0 {
		t.Errorf("missing %+v", res.Missing)
	}
	byID := map[string]service.Check{}
	for _, c := range res.Review {
		byID[c.ID] = c
	}
	if c := byID["steps"]; c.OK || c.Detail != "2 of 4 steps" || c.Step != "debts" {
		t.Errorf("steps: %+v", c)
	}
	if c := byID["honor"]; !c.OK || c.Title != "Honor matches the clinic’s books" || c.Detail != "Rp 58.400.000, locked" {
		t.Errorf("honor: %+v", c)
	}
	if c := byID["docs"]; !c.OK || c.Title != "No papers are missing" {
		t.Errorf("docs: %+v", c)
	}
	if c := byID["assets"]; c.ID != "" {
		// assets 235 M is below last year's 241 M: no check.
		t.Errorf("assets check should be absent: %+v", c)
	}
	if c := byID["held"]; !c.OK {
		t.Errorf("held: %+v", c)
	}

	// Missing papers, assets that rose without a note, a past year.
	ws := sample()
	ws.Documents = map[string]string{}
	ws.Income = append(ws.Income, domain.IncomeItem{ID: "i3", Section: "rent", Label: "Dividend", Amount: 3_000_000, DocNeeded: ptr("Dividend statement")})
	ws.LastYearAssets = ptr(int64(100_000_000))
	if _, err := s.Put(ctx, doc1, 0, 1, ws); err != nil {
		t.Fatal(err)
	}
	res, _ = s.Calculation(ctx, doc1, 0)
	if len(res.Missing) != 2 || res.Missing[1].ItemID != "i3" || res.Missing[1].Need != "Dividend statement" || res.Missing[1].Amount != 3_000_000 {
		t.Errorf("missing: %+v", res.Missing)
	}
	byID = map[string]service.Check{}
	for _, c := range res.Review {
		byID[c.ID] = c
	}
	if c := byID["docs"]; c.OK || c.Title != "2 documents are missing" || c.Step != "income" || c.Detail != "Salary at RSU Harapan Medika, Dividend" {
		t.Errorf("docs: %+v", c)
	}
	if c := byID["assets"]; c.OK || c.Title != "Assets rose by Rp 135.000.000 since 2025" || c.Step != "assets" {
		t.Errorf("assets: %+v", c)
	}
	// A past year reads twelve months and ends on 31 December; a doctor with no clinic has no honor.
	b.calls = nil
	if _, err := s.Put(ctx, doc1, 2025, 0, sample()); err != nil {
		t.Fatal(err)
	}
	res, _ = s.Calculation(ctx, doc1, 2025)
	if res.Honor.To != "2025-12-31" || b.calls[0] != 12 {
		t.Errorf("past year: %+v %v", res.Honor, b.calls)
	}
	d.members["u1"] = []domain.Membership{{FacilityID: "f1", Role: "nurse", Kind: "clinic"}}
	res, _ = s.Calculation(ctx, doc1, 0)
	if res.Honor.Fee != 0 || res.Review[1].Title != "No honor from a clinic’s books" {
		t.Errorf("no honor: %+v %+v", res.Honor, res.Review[1])
	}
	// Two clinics add up; the rate shown is the effective one.
	d.members["u1"] = []domain.Membership{{FacilityID: "f1", Role: "doctor", Kind: "clinic"}, {FacilityID: "f9", Role: "doctor", Kind: "clinic"}, {FacilityID: "f9", Role: "doctor", Kind: "clinic"}}
	b.by["f9"] = domain.Honor{Fee: 1_600_000, Held: 80_000, RateBP: 500}
	res, _ = s.Calculation(ctx, doc1, 0)
	if res.Honor.Fee != 60_000_000 || res.Honor.Held != 1_540_000 || res.Honor.Rate != 2.57 {
		t.Errorf("two clinics: %+v", res.Honor)
	}
}

func TestTaxIDFromAccounting(t *testing.T) {
	s, _, _, _, d := setup()
	ctx := context.Background()
	d.taxID = "3174010101800009"
	v, _ := s.Get(ctx, doc1, 0)
	if v.Worksheet.Family.TaxID != "3174010101800009" {
		t.Errorf("offered when none is entered: %q", v.Worksheet.Family.TaxID)
	}
	ws := sample() // has its own tax ID
	_, _ = s.Put(ctx, doc2, 0, 0, ws)
	if v, _ := s.Get(ctx, doc2, 0); v.Worksheet.Family.TaxID != "3174010101800001" {
		t.Errorf("the worksheet's own wins: %q", v.Worksheet.Family.TaxID)
	}
}

func TestHandover(t *testing.T) {
	s, _, _, r, _ := setup()
	ctx := context.Background()
	if _, err := s.Handover(ctx, doc1, 0, "accountant"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("nothing saved: %v", err)
	}
	_, _ = s.Put(ctx, doc1, 0, 0, sample())
	if _, err := s.Handover(ctx, doc1, 0, "post"); err == nil {
		t.Error("method")
	}
	if at, err := s.Handover(ctx, doc1, 0, "worksheet"); err != nil || at != nil {
		t.Errorf("worksheet leaves the date alone: %v %v", err, at)
	}
	at, err := s.Handover(ctx, doc1, 0, "accountant")
	if err != nil || at == nil || *at != "2026-11-29" {
		t.Errorf("accountant: %v %v", err, at)
	}
	if v, _ := s.Get(ctx, doc1, 0); v.HandedOverAt == nil || *v.HandedOverAt != "2026-11-29" {
		t.Errorf("stored: %+v", v.HandedOverAt)
	}
	if _, err := s.Handover(ctx, doc2, 0, "accountant"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another doctor has no worksheet: %v", err)
	}
	if _, err := s.Handover(ctx, authctx.Principal{UserID: "u5", FacilityID: "f1", Role: "staff"}, 0, "accountant"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if got := r.actions[len(r.actions)-1]; got != "mytax.handover" {
		t.Errorf("audit %v", r.actions)
	}
}

func TestWorksheetExport(t *testing.T) {
	s, _, _, r, _ := setup()
	ctx := context.Background()
	ws := sample()
	ws.Income[1].Label = `=HYPERLINK("http://evil")`
	ws.Debts[0].Label = `<script>alert(1)</script>, loan`
	if _, err := s.Put(ctx, doc1, 0, 0, ws); err != nil {
		t.Fatal(err)
	}
	body, ctype, name, err := s.Worksheet(ctx, doc1, 0, "csv")
	text := string(body)
	if err != nil || ctype != "text/csv; charset=utf-8" || name != "tax-worksheet-2026.csv" || !strings.HasPrefix(text, "\ufeffPersonal tax worksheet,2026\n") {
		t.Fatalf("csv: %v %s %s\n%s", err, ctype, name, text)
	}
	for _, want := range []string{"Name,dr. Anindya", "Honor from the clinic (locked),58400000", `"'=HYPERLINK(""http://evil"") (not counted)",1200000`, "Income that is taxed,85400000", "First Rp 60.000.000 at 5%,3000000", "Still to pay,-650000"} {
		if !strings.Contains(text, want) {
			t.Errorf("csv missing %q:\n%s", want, text)
		}
	}
	body, ctype, name, err = s.Worksheet(ctx, doc1, 0, "")
	page := string(body)
	if err != nil || ctype != "text/html; charset=utf-8" || name != "tax-worksheet-2026.html" || strings.Contains(page, "<script>alert") || !strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;, loan") {
		t.Fatalf("html: %v %s %s", err, ctype, name)
	}
	for _, want := range []string{"Personal tax worksheet, 2026", "dr. Anindya · prepared 2026-11-29, figures to 2026-11-29", "Not yet confirmed: income, valuation, debts, untaxed, dependants.", "K/1", "More paid than the tax (refund to ask for)", "Rp 650.000"} {
		if !strings.Contains(page, want) {
			t.Errorf("html missing %q", want)
		}
	}
	if _, _, _, err := s.Worksheet(ctx, doc1, 0, "pdf"); err == nil {
		t.Error("format")
	}
	if _, _, _, err := s.Worksheet(ctx, authctx.Principal{UserID: "u5", FacilityID: "f1", Role: "staff"}, 0, "csv"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if got := strings.Join(r.actions, ","); got != "mytax.update,mytax.export,mytax.export" {
		t.Errorf("audit %s", got)
	}
}
