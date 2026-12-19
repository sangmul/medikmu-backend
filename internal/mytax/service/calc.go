package service

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
)

// DefaultRules are sample figures. They stay not verified until an accountant writes a source next to them; the server never asserts
// that they are correct.
func DefaultRules() domain.Rules {
	up := func(v int64) *int64 { return &v }
	return domain.Rules{
		UntaxedBase: 54_000_000, UntaxedMarried: 4_500_000, UntaxedPerDependant: 4_500_000, MaxDependants: 3, Deductions: 6_000_000,
		Layers:  []domain.Layer{{UpTo: up(60_000_000), Rate: 5}, {UpTo: up(250_000_000), Rate: 15}, {UpTo: up(500_000_000), Rate: 25}, {UpTo: up(5_000_000_000), Rate: 30}, {UpTo: nil, Rate: 35}},
		Sources: map[string]string{},
	}
}

// Verified says which rule groups have a source written down.
func Verified(r domain.Rules) map[string]bool {
	out := map[string]bool{}
	for _, k := range domain.SourceKeys {
		out[k] = strings.TrimSpace(r.Sources[k]) != ""
	}
	return out
}

// Rp formats rupiah with dots: Rp 1.250.000 (the sign is dropped; callers say which way it goes).
func Rp(n int64) string {
	if n < 0 {
		n = -n
	}
	d := strconv.FormatInt(n, 10)
	var parts []string
	for len(d) > 3 {
		parts = append([]string{d[len(d)-3:]}, parts...)
		d = d[:len(d)-3]
	}
	parts = append([]string{d}, parts...)
	return "Rp " + strings.Join(parts, ".")
}

// Untaxed is the amount left untaxed for the household.
type Untaxed struct {
	Status                   string
	You, Married, Dependants int64
	DependantCount           int
	Total                    int64
}

// CountedDependants is the number of dependants marked as counting.
func CountedDependants(f domain.Family) int {
	n := 0
	for _, d := range f.Dependants {
		if d.Counts {
			n++
		}
	}
	return n
}

// UntaxedFor works out the household's untaxed amount: the base, plus the married amount, plus a per-dependant amount for up to MaxDependants.
func UntaxedFor(f domain.Family, r domain.Rules) Untaxed {
	n := CountedDependants(f)
	if n > r.MaxDependants {
		n = r.MaxDependants
	}
	var married int64
	prefix := "TK"
	if f.Marital == "married" {
		married, prefix = r.UntaxedMarried, "K"
	}
	per := int64(n) * r.UntaxedPerDependant
	return Untaxed{Status: fmt.Sprintf("%s/%d", prefix, n), You: r.UntaxedBase, Married: married, Dependants: per, DependantCount: n, Total: r.UntaxedBase + married + per}
}

// Line is one layer of the tax.
type Line struct {
	Label string
	Base  int64
	Rate  float64
	Tax   int64
}

func rateBP(rate float64) int64 { return int64(math.Round(rate * 100)) }

// LayersOf applies the layers from the bottom: the first part of the taxable income at the first rate, and so on. Each layer's tax is
// rounded half up in integer arithmetic.
func LayersOf(taxable int64, layers []domain.Layer) []Line {
	out := []Line{}
	left, from := taxable, int64(0)
	for _, l := range layers {
		if left <= 0 {
			break
		}
		var size int64
		if l.UpTo == nil {
			size = left
		} else if *l.UpTo > from {
			size = *l.UpTo - from
		}
		base := left
		if size < base {
			base = size
		}
		if base > 0 {
			label := "Next " + Rp(size)
			switch {
			case len(out) == 0:
				label = "First " + Rp(size)
			case l.UpTo == nil:
				label = "The rest"
			}
			out = append(out, Line{Label: label, Base: base, Rate: l.Rate, Tax: (base*rateBP(l.Rate) + 5000) / 10000})
		}
		left -= base
		if l.UpTo != nil {
			from = *l.UpTo
		}
	}
	return out
}

// Calculation is the tax for the year so far.
type Calculation struct {
	Income, Deductions, Net, Untaxed, Taxable  int64
	Lines                                      []Line
	Tax, HeldByClinic, PaidByYou, Covered, Due int64
}

// Calculate works out the tax: income less the allowed deductions, less the untaxed amount, run through the layers; what the clinic held
// back and what the practitioner paid in instalments are taken off. Due is positive when tax remains to pay and negative for a refund.
func Calculate(income int64, ws domain.Worksheet, held int64) Calculation {
	r := ws.Rules
	deductions := r.Deductions
	if income < deductions {
		deductions = income
	}
	net := income - deductions
	untaxed := UntaxedFor(ws.Family, r).Total
	taxable := net - untaxed
	if taxable < 0 {
		taxable = 0
	}
	lines := LayersOf(taxable, r.Layers)
	var tax int64
	for _, l := range lines {
		tax += l.Tax
	}
	paid := ws.Instalments.Amount
	return Calculation{Income: income, Deductions: deductions, Net: net, Untaxed: untaxed, Taxable: taxable, Lines: lines, Tax: tax,
		HeldByClinic: held, PaidByYou: paid, Covered: held + paid, Due: tax - held - paid}
}

// MissingDoc is an income item that needs a paper nobody has noted yet.
type MissingDoc struct {
	ItemID, Label, Need string
	Amount              int64
}

// MissingDocs lists the income items that ask for a paper (and have an amount) with no reference noted.
func MissingDocs(ws domain.Worksheet) []MissingDoc {
	out := []MissingDoc{}
	for _, i := range ws.Income {
		if i.DocNeeded != nil && *i.DocNeeded != "" && i.Amount > 0 && strings.TrimSpace(ws.Documents[i.ID]) == "" {
			out = append(out, MissingDoc{ItemID: i.ID, Label: i.Label, Amount: i.Amount, Need: *i.DocNeeded})
		}
	}
	return out
}

// Check is a line of the review.
type Check struct {
	ID, Title, Detail string
	OK                bool
	Step              string
}

// ReviewChecks is the list before the worksheet goes to the accountant.
func ReviewChecks(ws domain.Worksheet, honor HonorTotals, calc Calculation, year int) []Check {
	four := []string{"income", "assets", "debts", "family"}
	done, firstOpen := 0, ""
	for _, k := range four {
		if ws.Done[k] {
			done++
		} else if firstOpen == "" {
			firstOpen = k
		}
	}
	docs := MissingDocs(ws)
	var total int64
	for _, a := range ws.Assets {
		total += a.Amount
	}
	checks := []Check{{ID: "steps", Title: "Income, assets, debts and family are complete", Detail: fmt.Sprintf("%d of 4 steps", done), OK: done == 4, Step: firstOpen}}
	h := Check{ID: "honor", OK: true}
	if honor.Fee > 0 {
		h.Title, h.Detail = "Honor matches the clinic’s books", Rp(honor.Fee)+", locked"
	} else {
		h.Title, h.Detail = "No honor from a clinic’s books", "If you work at a clinic that uses this app, its fees show here. Otherwise add your income yourself."
	}
	checks = append(checks, h)
	d := Check{ID: "docs", OK: len(docs) == 0}
	switch {
	case len(docs) == 0:
		d.Title, d.Detail = "No papers are missing", "Every item that needs a paper has one noted."
	default:
		verb := "are"
		noun := "documents"
		if len(docs) == 1 {
			verb, noun = "is", "document"
		}
		labels := make([]string, len(docs))
		for i, m := range docs {
			labels[i] = m.Label
		}
		d.Title, d.Detail, d.Step = fmt.Sprintf("%d %s %s missing", len(docs), noun, verb), strings.Join(labels, ", "), "income"
	}
	checks = append(checks, d)
	if ws.LastYearAssets != nil && total-*ws.LastYearAssets > 0 {
		noted := strings.TrimSpace(ws.AssetNote) != ""
		detail := "Add a note about what changed, for example the land plot."
		if noted {
			detail = "Your note is saved with the return."
		}
		checks = append(checks, Check{ID: "assets", Title: fmt.Sprintf("Assets rose by %s since %d", Rp(total-*ws.LastYearAssets), year-1), Detail: detail, OK: noted, Step: "assets"})
	}
	match := calc.HeldByClinic == honor.Held
	title := "Tax held back matches the clinic’s slip"
	if !match {
		title = "Tax held back differs from the clinic’s slip"
	}
	checks = append(checks, Check{ID: "held", Title: title, Detail: Rp(calc.HeldByClinic), OK: match})
	return checks
}

// HonorTotals is the practitioner's fees across the facilities where they work.
type HonorTotals struct {
	Fee, Held int64
	Rate      float64
	To        string
}
