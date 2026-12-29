package service

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/csvsafe"
)

func assetsTotal(ws domain.Worksheet) (n int64) {
	for _, a := range ws.Assets {
		n += a.Amount
	}
	return n
}

func debtsTotal(ws domain.Worksheet) (n int64) {
	for _, d := range ws.Debts {
		n += d.Amount
	}
	return n
}

// WorksheetHTML is a page to print or save as PDF for the accountant. It carries the figures and says plainly what is unverified.
func WorksheetHTML(name string, year int, date string, r Result) string {
	ws, calc, honor := r.Worksheet, r.Calculation, r.Honor
	u := r.Untaxed
	var unverified []string
	for _, k := range domain.SourceKeys {
		if !r.Verified[k] {
			unverified = append(unverified, k)
		}
	}
	esc := html.EscapeString
	rows := func(items [][2]string) string {
		var b strings.Builder
		for _, it := range items {
			fmt.Fprintf(&b, `<tr><td>%s</td><td style="text-align:right">%s</td></tr>`, esc(it[0]), esc(it[1]))
		}
		return b.String()
	}
	inc := [][2]string{{"Honor from the clinic's books (locked)", Rp(honor.Fee)}}
	for _, x := range ws.Income {
		l := x.Label
		if !x.Counted {
			l += " (not counted)"
		}
		inc = append(inc, [2]string{l, Rp(x.Amount)})
	}
	inc = append(inc, [2]string{"Counted as income", Rp(calc.Income)})
	var ast [][2]string
	for _, x := range ws.Assets {
		ast = append(ast, [2]string{x.Label, Rp(x.Amount)})
	}
	ast = append(ast, [2]string{"Total assets", Rp(assetsTotal(ws))})
	var dbt [][2]string
	for _, x := range ws.Debts {
		dbt = append(dbt, [2]string{x.Label, Rp(x.Amount)})
	}
	dbt = append(dbt, [2]string{"Total debts", Rp(debtsTotal(ws))})
	status := u.Status
	if ws.Family.Marital == "married" {
		sp := ws.Family.Spouse
		if sp == "" {
			sp = "-"
		}
		status += ", spouse " + sp + " (" + ws.Family.SpouseReturn + " return)"
	}
	taxID := ws.Family.TaxID
	if taxID == "" {
		taxID = "not entered"
	}
	fam := [][2]string{{"Status", status}, {"Tax ID", taxID}, {"Dependants counted", strconv.Itoa(u.DependantCount)}, {"Untaxed amount", Rp(u.Total)}}
	tax := [][2]string{{"Income counted", Rp(calc.Income)}, {"Allowed deductions (sample)", "- " + Rp(calc.Deductions)}, {"Net income", Rp(calc.Net)},
		{"Untaxed amount, status " + u.Status, "- " + Rp(calc.Untaxed)}, {"Income that is taxed", Rp(calc.Taxable)}}
	for _, l := range calc.Lines {
		tax = append(tax, [2]string{fmt.Sprintf("%s at %s%%", l.Label, strconv.FormatFloat(l.Rate, 'f', -1, 64)), Rp(l.Tax)})
	}
	paid := "Paid by you"
	if ws.Instalments.Label != "" {
		paid += ", " + ws.Instalments.Label
	}
	last := [2]string{"Still to pay", Rp(calc.Due)}
	if calc.Due < 0 {
		last = [2]string{"More paid than the tax (refund to ask for)", Rp(calc.Due)}
	}
	tax = append(tax, [2]string{"Tax for the year, so far", Rp(calc.Tax)}, [2]string{"Held back by the clinic", "- " + Rp(calc.HeldByClinic)}, [2]string{paid, "- " + Rp(calc.PaidByYou)}, last)
	notYet := "nothing"
	if len(unverified) > 0 {
		notYet = strings.Join(unverified, ", ")
	}
	note := ""
	if strings.TrimSpace(ws.AssetNote) != "" {
		note = `<p class="s">Note: ` + esc(ws.AssetNote) + `</p>`
	}
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Tax worksheet ` + strconv.Itoa(year) + `, ` + esc(name) + `</title><style>
body{font:14px/1.45 system-ui,sans-serif;color:#0f2a33;max-width:860px;margin:32px auto;padding:0 24px}h1{font-size:22px;margin:0}h2{font-size:15px;margin:24px 0 6px;border-bottom:2px solid #0b7f70;padding-bottom:3px}
table{border-collapse:collapse;width:100%}td{border:1px solid #d5e0de;padding:5px 8px;font-size:13px}.s{color:#4a6068;font-size:12px}.w{background:#fff8dc;border:1px dashed #c9a227;padding:8px 10px;margin:10px 0}@media print{body{margin:0}}</style></head><body>
<h1>Personal tax worksheet, ` + strconv.Itoa(year) + `</h1><p class="s">` + esc(name) + ` · prepared ` + esc(date) + `, figures to ` + esc(honor.To) + `. For your accountant to check. This is not a filed return.</p>
<div class="w"><b>Sample figures.</b> Rates, untaxed amounts and deductions are samples until an accountant fills in their source. Not yet confirmed: ` + esc(notYet) + `.</div>
<h2>A. Income</h2><table>` + rows(inc) + `</table>
<h2>B. Assets</h2><table>` + rows(ast) + `</table>` + note + `
<h2>C. Debts</h2><table>` + rows(dbt) + `</table>
<h2>E. Family</h2><table>` + rows(fam) + `</table>
<h2>D. Tax so far</h2><table>` + rows(tax) + `</table>
<p class="s">This is for 1 January to ` + esc(honor.To) + `. The final figure is for the whole year.</p></body></html>`
}

// csvText quotes a text cell and neutralises spreadsheet formulas; numbers are written as they are.
func csvText(v string) string {
	v = csvsafe.Cell(v)
	if strings.ContainsAny(v, "\",\n") {
		v = `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}

// WorksheetCSV is every line of the worksheet as a spreadsheet.
func WorksheetCSV(name string, year int, r Result) string {
	ws, calc, honor := r.Worksheet, r.Calculation, r.Honor
	var b strings.Builder
	row := func(label string, val ...any) {
		b.WriteString(csvText(label))
		for _, v := range val {
			b.WriteByte(',')
			switch x := v.(type) {
			case string:
				b.WriteString(csvText(x))
			default:
				fmt.Fprint(&b, x)
			}
		}
		b.WriteByte('\n')
	}
	b.WriteString("\ufeff")
	row("Personal tax worksheet", year)
	row("Name", name)
	row("Figures to", honor.To)
	row("Sample figures, not confirmed until an accountant adds a source")
	row("")
	row("A. Income", "Rp")
	row("Honor from the clinic (locked)", honor.Fee)
	for _, x := range ws.Income {
		l := x.Label
		if !x.Counted {
			l += " (not counted)"
		}
		row(l, x.Amount)
	}
	row("Counted as income", calc.Income)
	row("")
	row("B. Assets", "Rp")
	for _, x := range ws.Assets {
		row(x.Label, x.Amount)
	}
	row("Total assets", assetsTotal(ws))
	row("")
	row("C. Debts", "Rp")
	for _, x := range ws.Debts {
		row(x.Label, x.Amount)
	}
	row("Total debts", debtsTotal(ws))
	row("")
	row("D. Tax", "Rp")
	row("Net income", calc.Net)
	row("Untaxed amount", calc.Untaxed)
	row("Income that is taxed", calc.Taxable)
	for _, l := range calc.Lines {
		row(fmt.Sprintf("%s at %s%%", l.Label, strconv.FormatFloat(l.Rate, 'f', -1, 64)), l.Tax)
	}
	row("Tax for the year, so far", calc.Tax)
	row("Held back by the clinic", calc.HeldByClinic)
	row("Paid by you", calc.PaidByYou)
	row("Still to pay", calc.Due)
	return b.String()
}

// Worksheet returns the caller's worksheet as a printable page (format html) or a spreadsheet (csv). It is personal financial data:
// the export is audited (the year and format only) and callers must not cache it.
func (s *Service) Worksheet(ctx context.Context, a authctx.Principal, year int, format string) ([]byte, string, string, error) {
	if err := s.practitioner(ctx, a); err != nil {
		return nil, "", "", err
	}
	if format == "" {
		format = "html"
	}
	if format != "html" && format != "csv" {
		return nil, "", "", &domain.ValidationError{Fields: map[string]string{"format": "html or csv"}}
	}
	y, err := s.year(year)
	if err != nil {
		return nil, "", "", err
	}
	v, err := s.load(ctx, a, y)
	if err != nil {
		return nil, "", "", err
	}
	r, err := s.result(ctx, a, v)
	if err != nil {
		return nil, "", "", err
	}
	name, err := s.dir.Name(ctx, a.UserID)
	if err != nil {
		return nil, "", "", fmt.Errorf("name: %w", err)
	}
	if err := s.record(ctx, a, "mytax.export", map[string]any{"year": y, "format": format}); err != nil {
		return nil, "", "", err
	}
	if format == "csv" {
		return []byte(WorksheetCSV(name, y, r)), "text/csv; charset=utf-8", "tax-worksheet-" + strconv.Itoa(y) + ".csv", nil
	}
	return []byte(WorksheetHTML(name, y, s.today().Format(domain.DateLayout), r)), "text/html; charset=utf-8", "tax-worksheet-" + strconv.Itoa(y) + ".html", nil
}
