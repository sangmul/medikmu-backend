package pdf_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

func TestDocumentRoundTrip(t *testing.T) {
	d := pdf.New("Resep RX-26-000001", "rx-1")
	d.Footer = "Klinik Sehat"
	d.Watermark = "DRAFT"
	w := d.NewWriter()
	w.Text("Prescription (RX) – Ünïcode: André, Müller, Siti Nurhaliza µg x10^3/uL ≥ 5", pdf.Style{Size: 14, Bold: true}, 0)
	w.Pair("Patient:", "Salsabila Nur", pdf.Style{})
	w.Table([]pdf.Col{{Title: "Test", Width: 200}, {Title: "Result", Width: 100, Align: pdf.Right}}, [][]string{{"Leukocytes", "12.1 x10^3/uL"}})
	out := d.Bytes()
	if !bytes.HasPrefix(out, []byte("%PDF-1.4")) || !bytes.HasSuffix(bytes.TrimSpace(out), []byte("%%EOF")) {
		t.Fatal("not a pdf")
	}
	text, err := pdf.ExtractText(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Prescription (RX) – Ünïcode: André, Müller", "Siti Nurhaliza µg x10^3/uL >= 5", "Salsabila Nur", "12.1 x10^3/uL", "DRAFT", "Klinik Sehat", "Page 1 of 1"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if pdf.Metadata(out, "Title") != "Resep RX-26-000001" || pdf.Metadata(out, "TemplateVersion") != "rx-1" {
		t.Errorf("metadata: %q %q", pdf.Metadata(out, "Title"), pdf.Metadata(out, "TemplateVersion"))
	}
}

func TestParenthesesAndBackslashesAreEscaped(t *testing.T) {
	d := pdf.New("t", "v")
	d.NewWriter().Text(`Paracetamol (500 mg) \ tablet`, pdf.Style{}, 0)
	text, _ := pdf.ExtractText(d.Bytes())
	if !strings.Contains(text, `Paracetamol (500 mg) \ tablet`) {
		t.Errorf("%s", text)
	}
}

func TestWrapAndPaging(t *testing.T) {
	long := strings.Repeat("kata ", 400)
	lines := pdf.Wrap(long, pdf.Style{}, 200)
	for _, l := range lines {
		if pdf.TextWidth(l, pdf.Style{}) > 200 {
			t.Fatalf("line too wide: %q", l)
		}
	}
	if got := pdf.Wrap(strings.Repeat("x", 300), pdf.Style{}, 100); len(got) < 3 {
		t.Errorf("an unbreakable word is cut: %d lines", len(got))
	}
	d := pdf.New("long", "v")
	w := d.NewWriter()
	for i := 0; i < 120; i++ {
		w.Text("line", pdf.Style{}, 0)
	}
	text, _ := pdf.ExtractText(d.Bytes())
	if !strings.Contains(text, "Page 3 of 3") && !strings.Contains(text, "Page 2 of 2") {
		t.Errorf("paging: %s", text[len(text)-80:])
	}
	// A table repeats its header after a page break.
	d = pdf.New("table", "v")
	w = d.NewWriter()
	var rows [][]string
	for i := 0; i < 80; i++ {
		rows = append(rows, []string{"row", "1"})
	}
	w.Table([]pdf.Col{{Title: "HEADER", Width: 100}, {Title: "N", Width: 50}}, rows)
	text, _ = pdf.ExtractText(d.Bytes())
	if strings.Count(text, "HEADER") < 2 {
		t.Errorf("header not repeated: %d", strings.Count(text, "HEADER"))
	}
}
