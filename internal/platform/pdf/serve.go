package pdf

import (
	"context"
	"net/http"
	"strings"
)

// Letterhead is the facility block at the top of a printed document.
type Letterhead struct{ Name, Address, Phone string }

// Practitioner is the identity of the person who signs a document. Empty fields are left out of the page.
type Practitioner struct{ FullName, STR, SIP string }

// Identity is the consumer-side port every printing module uses to read the letterhead and the practitioner block. The
// adapter lives in cmd/api. Without one a document has no letterhead and no registration numbers.
type Identity interface {
	Letterhead(ctx context.Context, facilityID string) (Letterhead, error)
	Practitioner(ctx context.Context, userID string) (Practitioner, error)
}

// File is a generated document.
type File struct {
	Name string // without a path; ends in .pdf
	Data []byte
}

// Header draws the letterhead: the facility name, its address and phone, then a rule.
func Header(w *Writer, l Letterhead, title string) {
	if l.Name != "" {
		w.Aligned(l.Name, Style{Size: 14, Bold: true}, 0, PageWidth-2*Margin, Center)
	}
	var lines []string
	if l.Address != "" {
		lines = append(lines, l.Address)
	}
	if l.Phone != "" {
		lines = append(lines, "Tel. "+l.Phone)
	}
	if len(lines) > 0 {
		w.Aligned(strings.Join(lines, "  |  "), Style{Size: 9, Gray: 0.3}, 0, PageWidth-2*Margin, Center)
	}
	w.Rule()
	w.Gap(4)
	if title != "" {
		w.Aligned(title, Style{Size: 13, Bold: true}, 0, PageWidth-2*Margin, Center)
		w.Gap(4)
	}
}

// SignatureBlock draws the typed signature block of a practitioner.
func SignatureBlock(w *Writer, p Practitioner, role string) {
	w.Gap(14)
	w.Aligned(role, Style{Size: 9, Gray: 0.3}, 0, PageWidth-2*Margin, Right)
	w.Gap(28)
	if p.FullName != "" {
		w.Aligned(p.FullName, Style{Size: 10, Bold: true}, 0, PageWidth-2*Margin, Right)
	}
	if p.STR != "" {
		w.Aligned("STR "+p.STR, Style{Size: 9}, 0, PageWidth-2*Margin, Right)
	}
	if p.SIP != "" {
		w.Aligned("SIP "+p.SIP, Style{Size: 9}, 0, PageWidth-2*Margin, Right)
	}
}

// Serve writes the document as an authenticated, never cached response. download switches inline to attachment.
func Serve(w http.ResponseWriter, f File, download bool) {
	disposition := "inline"
	if download {
		disposition = "attachment"
	}
	name := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 32 || r > 126 {
			return '_'
		}
		return r
	}, f.Name)
	h := w.Header()
	h.Set("Content-Type", "application/pdf")
	h.Set("Content-Disposition", disposition+`; filename="`+name+`"`)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.Data)
}

// FileName builds a safe file name from parts such as "resep" and a number.
func FileName(parts ...string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '-'
	}, strings.Join(parts, "-")), "-") + ".pdf"
}
