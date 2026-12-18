// Package pdf writes simple A4 documents with the standard library only: Helvetica text in WinAnsi, rules, tables with
// wrapped cells, a page footer and an optional diagonal watermark. It exists for the printable medical documents (#25); it
// is deliberately small, so a real PDF library can replace it without touching the callers (docs/adr/0007-server-pdfs.md).
// Content streams are Flate compressed; ExtractText reads them back for tests.
package pdf

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode/utf8"
)

// A4 in points.
const (
	PageWidth  = 595.0
	PageHeight = 842.0
	Margin     = 48.0
)

// Style is the look of a run of text.
type Style struct {
	Size float64 // points, default 10
	Bold bool
	Gray float64 // 0 black .. 1 white, default black
}

func (s Style) size() float64 {
	if s.Size == 0 {
		return 10
	}
	return s.Size
}

// Align places text inside a column.
type Align int

// Alignments.
const (
	Left Align = iota
	Right
	Center
)

// Doc is a document under construction.
type Doc struct {
	Title     string
	Producer  string
	Version   string // template version, stamped in the metadata
	Watermark string // drawn on every page when set
	Footer    string // left footer text, every page, followed by "Page n of m"
	pages     []*page
}

type page struct{ b bytes.Buffer }

// New returns an empty document.
func New(title, templateVersion string) *Doc {
	return &Doc{Title: title, Version: templateVersion, Producer: "medikmu-backend"}
}

// Writer flows content down the pages of a document.
type Writer struct {
	d *Doc
	p *page
	y float64 // the top of the next line, measured from the bottom edge
}

// NewWriter starts the first page.
func (d *Doc) NewWriter() *Writer {
	w := &Writer{d: d}
	w.newPage()
	return w
}

func (w *Writer) newPage() {
	w.p = &page{}
	w.d.pages = append(w.d.pages, w.p)
	w.y = PageHeight - Margin
}

// need makes room for h points, starting a new page when they do not fit.
func (w *Writer) need(h float64) {
	if w.y-h < Margin+24 { // the footer lives in the bottom margin
		w.newPage()
	}
}

// Gap leaves vertical space.
func (w *Writer) Gap(h float64) { w.y -= h }

// Rule draws a horizontal line across the text column.
func (w *Writer) Rule() {
	w.need(6)
	w.y -= 3
	fmt.Fprintf(&w.p.b, "0.6 G 0.5 w %.2f %.2f m %.2f %.2f l S\n", Margin, w.y, PageWidth-Margin, w.y)
	w.y -= 3
}

// Text writes wrapped text at the left margin, indented by indent points.
func (w *Writer) Text(s string, st Style, indent float64) {
	w.Aligned(s, st, indent, PageWidth-2*Margin-indent, Left)
}

// Aligned writes wrapped text in a column of the given width.
func (w *Writer) Aligned(s string, st Style, x, width float64, a Align) {
	lead := st.size() * 1.25
	for _, line := range Wrap(s, st, width) {
		w.need(lead)
		w.y -= lead
		w.line(Margin+x, width, line, st, a)
	}
}

func (w *Writer) line(x, width float64, s string, st Style, a Align) {
	tw := TextWidth(s, st)
	switch a {
	case Right:
		x += width - tw
	case Center:
		x += (width - tw) / 2
	}
	w.p.text(x, w.y, s, st)
}

func (p *page) text(x, y float64, s string, st Style) {
	if s == "" {
		return
	}
	font := "F1"
	if st.Bold {
		font = "F2"
	}
	fmt.Fprintf(&p.b, "BT %.3f g /%s %.1f Tf %.2f %.2f Td (%s) Tj ET\n", st.Gray, font, st.size(), x, y, encode(s))
}

// Pair writes "label: value" with the label in bold.
func (w *Writer) Pair(label, value string, st Style) {
	lw := TextWidth(label+" ", Style{Size: st.size(), Bold: true})
	lines := Wrap(value, st, PageWidth-2*Margin-lw)
	if len(lines) == 0 {
		lines = []string{""}
	}
	lead := st.size() * 1.25
	for i, l := range lines {
		w.need(lead)
		w.y -= lead
		if i == 0 {
			w.p.text(Margin, w.y, label, Style{Size: st.size(), Bold: true, Gray: st.Gray})
		}
		w.p.text(Margin+lw, w.y, l, st)
	}
}

// Col is a table column.
type Col struct {
	Title string
	Width float64 // points
	Align Align
}

// Table draws a header row and the rows, wrapping cells and repeating the header after a page break.
func (w *Writer) Table(cols []Col, rows [][]string) {
	head := Style{Size: 9, Bold: true}
	body := Style{Size: 9}
	w.tableRow(cols, titles(cols), head, true)
	for _, r := range rows {
		h := rowHeight(cols, r, body)
		if w.y-h < Margin+24 {
			w.newPage()
			w.tableRow(cols, titles(cols), head, true)
		}
		w.tableRow(cols, r, body, false)
	}
}

func titles(cols []Col) []string {
	t := make([]string, len(cols))
	for i, c := range cols {
		t[i] = c.Title
	}
	return t
}

func rowHeight(cols []Col, cells []string, st Style) float64 {
	most := 1
	for i, c := range cols {
		if i < len(cells) {
			if n := len(Wrap(cells[i], st, c.Width-6)); n > most {
				most = n
			}
		}
	}
	return float64(most)*st.size()*1.25 + 4
}

func (w *Writer) tableRow(cols []Col, cells []string, st Style, header bool) {
	h := rowHeight(cols, cells, st)
	w.need(h)
	top := w.y
	x := Margin
	lead := st.size() * 1.25
	for i, c := range cols {
		cell := ""
		if i < len(cells) {
			cell = cells[i]
		}
		y := top
		for _, l := range Wrap(cell, st, c.Width-6) {
			y -= lead
			tw := TextWidth(l, st)
			tx := x + 3
			switch c.Align {
			case Right:
				tx = x + c.Width - 3 - tw
			case Center:
				tx = x + (c.Width-tw)/2
			}
			w.p.text(tx, y, l, st)
		}
		x += c.Width
	}
	w.y = top - h
	gray := "0.85"
	if header {
		gray = "0.55"
	}
	fmt.Fprintf(&w.p.b, "%s G 0.4 w %.2f %.2f m %.2f %.2f l S\n", gray, Margin, w.y+1, x, w.y+1)
}

// Bytes finishes the document: footers, watermark, then the file.
func (d *Doc) Bytes() []byte {
	total := len(d.pages)
	for i, p := range d.pages {
		if d.Watermark != "" {
			fmt.Fprintf(&p.b, "BT 0.88 g /F2 80 Tf 0.7071 0.7071 -0.7071 0.7071 150 250 Tm (%s) Tj ET\n", encode(d.Watermark))
		}
		foot := Style{Size: 8, Gray: 0.4}
		p.text(Margin, Margin-14, d.Footer, foot)
		pn := fmt.Sprintf("Page %d of %d", i+1, total)
		p.text(PageWidth-Margin-TextWidth(pn, foot), Margin-14, pn, foot)
	}
	var out bytes.Buffer
	var offsets []int
	obj := func(body string) {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	// 1 catalog, 2 pages, 3 and 4 fonts, 5 info, then a page and a content object per page.
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, total)
	for i := range d.pages {
		kids[i] = fmt.Sprintf("%d 0 R", 6+2*i)
	}
	obj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), total))
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	obj(fmt.Sprintf("<< /Title (%s) /Producer (%s) /TemplateVersion (%s) >>", encode(d.Title), encode(d.Producer), encode(d.Version)))
	for i, p := range d.pages {
		obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.0f %.0f] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>",
			PageWidth, PageHeight, 7+2*i))
		var z bytes.Buffer
		zw := zlib.NewWriter(&z)
		_, _ = zw.Write(p.b.Bytes())
		_ = zw.Close()
		obj(fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", z.Len(), z.String()))
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, o := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R /Info 5 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return out.Bytes()
}

// winAnsi maps the runes outside Latin-1 that WinAnsi has.
var winAnsi = map[rune]byte{'€': 0x80, '‚': 0x82, '„': 0x84, '…': 0x85, '‘': 0x91, '’': 0x92, '“': 0x93, '”': 0x94, '•': 0x95, '–': 0x96, '—': 0x97, '™': 0x99}

// toWinAnsi converts to WinAnsi bytes; what the font cannot show becomes "?" (≥ and ≤ become >= and <=).
func toWinAnsi(s string) []byte {
	s = strings.NewReplacer("≥", ">=", "≤", "<=", "→", "->", "×", "x", "\u00a0", " ", "\t", " ").Replace(s)
	out := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r':
			out = append(out, ' ')
		case r >= 32 && r < 127, r >= 0xa0 && r <= 0xff:
			out = append(out, byte(r&0xff)) // r is in 32..255 here
		default:
			if b, ok := winAnsi[r]; ok {
				out = append(out, b)
			} else {
				out = append(out, '?')
			}
		}
	}
	return out
}

// encode escapes a string for a PDF literal string.
func encode(s string) string {
	var b strings.Builder
	for _, c := range toWinAnsi(s) {
		switch c {
		case '(', ')', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

var helv = [95]int{278, 278, 355, 556, 556, 889, 667, 191, 333, 333, 389, 584, 278, 333, 278, 278, 556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
	1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778, 667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
	333, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556, 556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584}

var helvBold = [95]int{278, 333, 474, 556, 556, 889, 722, 238, 333, 333, 389, 584, 278, 333, 278, 278, 556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 333, 333, 584, 584, 584, 611,
	975, 722, 722, 722, 722, 667, 611, 778, 722, 278, 556, 722, 611, 833, 722, 778, 667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 333, 278, 333, 584, 556,
	333, 556, 611, 556, 611, 556, 333, 611, 611, 278, 278, 556, 278, 889, 611, 611, 611, 611, 389, 556, 333, 611, 556, 778, 556, 556, 500, 389, 280, 389, 584}

// TextWidth is the width of s in points (Helvetica metrics; accented letters count as 556/611).
func TextWidth(s string, st Style) float64 {
	table := &helv
	if st.Bold {
		table = &helvBold
	}
	total := 0
	for _, c := range toWinAnsi(s) {
		switch {
		case c >= 32 && c < 127:
			total += table[c-32]
		default:
			total += 556
		}
	}
	return float64(total) * st.size() / 1000
}

// Wrap breaks s into lines no wider than width, at spaces; a word wider than the line is cut.
func Wrap(s string, st Style, width float64) []string {
	var lines []string
	for _, para := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			if para == "" && s != "" {
				lines = append(lines, "")
			}
			continue
		}
		cur := ""
		for _, w := range words {
			for TextWidth(w, st) > width && utf8.RuneCountInString(w) > 1 { // cut a word that cannot fit
				cut := 1
				for cut < utf8.RuneCountInString(w) && TextWidth(string([]rune(w)[:cut+1]), st) <= width {
					cut++
				}
				if cur != "" {
					lines = append(lines, cur)
					cur = ""
				}
				lines = append(lines, string([]rune(w)[:cut]))
				w = string([]rune(w)[cut:])
			}
			next := w
			if cur != "" {
				next = cur + " " + w
			}
			if cur != "" && TextWidth(next, st) > width {
				lines = append(lines, cur)
				cur = w
			} else {
				cur = next
			}
		}
		if cur != "" {
			lines = append(lines, cur)
		}
	}
	return lines
}

// ExtractText returns the text shown by the document, one run per line (WinAnsi decoded to UTF-8). It reads only
// documents written by this package and exists for tests.
func ExtractText(data []byte) (string, error) {
	var out strings.Builder
	rest := data
	for {
		i := bytes.Index(rest, []byte(">>\nstream\n"))
		if i < 0 {
			break
		}
		rest = rest[i+len(">>\nstream\n"):]
		j := bytes.Index(rest, []byte("\nendstream"))
		if j < 0 {
			return "", fmt.Errorf("unterminated stream")
		}
		zr, err := zlib.NewReader(bytes.NewReader(rest[:j]))
		if err != nil {
			return "", err
		}
		content, err := io.ReadAll(zr)
		if err != nil {
			return "", err
		}
		rest = rest[j:]
		for _, line := range strings.Split(string(content), "\n") {
			a, b := strings.Index(line, "("), strings.LastIndex(line, ") Tj")
			if a < 0 || b < a {
				continue
			}
			out.WriteString(decodeWinAnsi(unescape(line[a+1 : b])))
			out.WriteByte('\n')
		}
	}
	return out.String(), nil
}

func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func decodeWinAnsi(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 && c < 0xa0 {
			for r, v := range winAnsi {
				if v == c {
					b.WriteRune(r)
				}
			}
			continue
		}
		b.WriteRune(rune(c))
	}
	return b.String()
}

// Metadata returns the value of an Info dictionary entry such as Title or TemplateVersion.
func Metadata(data []byte, key string) string {
	k := []byte("/" + key + " (")
	i := bytes.Index(data, k)
	if i < 0 {
		return ""
	}
	rest := data[i+len(k):]
	j := bytes.IndexByte(rest, ')')
	if j < 0 {
		return ""
	}
	return decodeWinAnsi(unescape(string(rest[:j])))
}

// Round1 rounds to one decimal place, for printed measurements.
func Round1(v float64) float64 { return math.Round(v*10) / 10 }
