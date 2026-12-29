package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// Template is stamped in the PDF metadata; bump it when the wording or layout changes.
const Template = "documents-v1"

// WithIdentity gives the PDFs their letterhead (the facility's name, address and phone).
func WithIdentity(i pdf.Identity) Option { return func(s *Service) { s.identity = i } }

// WithVerifyURL sets the public page printed on the letters ({base}/verify).
func WithVerifyURL(base string) Option {
	return func(s *Service) { s.verifyURL = strings.TrimRight(base, "/") + "/verify" }
}

var monthsID = [...]string{"Januari", "Februari", "Maret", "April", "Mei", "Juni", "Juli", "Agustus", "September", "Oktober", "November", "Desember"}

// DateID formats 2026-11-29 as "29 November 2026"; anything else is returned as it came.
func DateID(iso string) string {
	t, err := time.Parse(domain.DateLayout, iso)
	if err != nil {
		return iso
	}
	return fmt.Sprintf("%d %s %d", t.Day(), monthsID[t.Month()-1], t.Year())
}

var ones = [...]string{"nol", "satu", "dua", "tiga", "empat", "lima", "enam", "tujuh", "delapan", "sembilan", "sepuluh", "sebelas"}

// Terbilang spells 0..999 in Indonesian (days of rest, validity days).
func Terbilang(n int) string {
	switch {
	case n < 0 || n > 999:
		return fmt.Sprint(n)
	case n < 12:
		return ones[n]
	case n < 20:
		return ones[n-10] + " belas"
	case n < 100:
		s := ones[n/10] + " puluh"
		if n%10 > 0 {
			s += " " + ones[n%10]
		}
		return s
	case n < 200:
		s := "seratus"
		if n%100 > 0 {
			s += " " + Terbilang(n%100)
		}
		return s
	}
	s := ones[n/100] + " ratus"
	if n%100 > 0 {
		s += " " + Terbilang(n%100)
	}
	return s
}

// addDays returns the date n days after iso.
func addDays(iso string, n int) string {
	t, err := time.Parse(domain.DateLayout, iso)
	if err != nil {
		return iso
	}
	return t.AddDate(0, 0, n).Format(domain.DateLayout)
}

// PDF renders a letter for any member who may read it. Drafts get a DRAFT watermark and no number; void letters a diagonal
// "DIBATALKAN / VOID" with the void date. The read is audited as document.print.
func (s *Service) PDF(ctx context.Context, a authctx.Principal, id string) (pdf.File, error) {
	d, err := s.load(ctx, a, id, domain.CanRead)
	if err != nil {
		return pdf.File{}, err
	}
	v, _, err := parseContent(d.Type, d.Content)
	if err != nil {
		return pdf.File{}, err
	}
	if err := s.rec(ctx, a, "document.print", d, map[string]any{"status": d.Status}); err != nil {
		return pdf.File{}, err
	}
	var head pdf.Letterhead
	if s.identity != nil {
		if head, err = s.identity.Letterhead(ctx, d.FacilityID); err != nil {
			slog.Warn("letterhead unavailable for a document PDF", "document_id", d.ID, "error", err)
		}
	}
	title := strings.ToUpper(labels[d.Type])
	doc := pdf.New(labels[d.Type], Template)
	doc.Footer = head.Name
	switch d.Status {
	case domain.StatusDraft:
		doc.Watermark = "DRAFT"
	case domain.StatusVoid:
		doc.Watermark = "DIBATALKAN / VOID"
	}
	w := doc.NewWriter()
	pdf.Header(w, head, title)
	if d.Number != "" {
		w.Aligned("Nomor: "+d.Number, pdf.Style{Size: 10}, 0, pdf.PageWidth-2*pdf.Margin, pdf.Center)
	}
	w.Gap(8)
	body := pdf.Style{Size: 10.5}
	patient := func() {
		p := d.Patient
		w.Pair("Nama", p.Name, body)
		if p.DOB != "" {
			w.Pair("Tanggal lahir", DateID(p.DOB)+ageSuffix(p.Age), body)
		}
		if p.Sex != "" {
			w.Pair("Jenis kelamin", map[string]string{"M": "Laki-laki", "F": "Perempuan"}[p.Sex], body)
		}
		if p.Guardian != "" {
			w.Pair("Orang tua/wali", p.Guardian, body)
		}
		if p.MRN != "" {
			w.Pair("No. rekam medis", p.MRN, body)
		}
		w.Gap(6)
	}
	issued := ""
	if d.IssuedAt != nil {
		issued = d.IssuedAt.In(s.zone).Format(domain.DateLayout)
	}
	switch c := v.(type) {
	case *sickLeave:
		w.Text("Yang bertanda tangan di bawah ini, dokter pemeriksa, menerangkan bahwa:", body, 0)
		w.Gap(4)
		patient()
		to := ""
		if validDate(c.StartDate) && c.Days > 0 {
			to = addDays(c.StartDate, c.Days-1)
		}
		w.Text(fmt.Sprintf("telah diperiksa dan memerlukan istirahat selama %d (%s) hari, terhitung mulai tanggal %s sampai dengan %s.", c.Days, Terbilang(c.Days), DateID(c.StartDate), DateID(to)), body, 0)
		if c.ShowDiagnosis && c.Diagnosis != "" {
			w.Gap(4)
			w.Pair("Diagnosis", c.Diagnosis, body)
		}
		if c.Note != "" {
			w.Gap(4)
			w.Pair("Catatan", c.Note, body)
		}
		w.Gap(6)
		w.Text("Demikian surat keterangan ini dibuat untuk dipergunakan sebagaimana mestinya.", body, 0)
	case *healthCert:
		w.Text("Yang bertanda tangan di bawah ini, dokter pemeriksa, menerangkan bahwa setelah dilakukan pemeriksaan terhadap:", body, 0)
		w.Gap(4)
		patient()
		if c.Purpose != "" {
			w.Pair("Keperluan", c.Purpose, body)
		}
		if c.HeightCM != "" {
			w.Pair("Tinggi badan", c.HeightCM+" cm", body)
		}
		if c.WeightKG != "" {
			w.Pair("Berat badan", c.WeightKG+" kg", body)
		}
		if c.BP != "" {
			w.Pair("Tekanan darah", c.BP+" mmHg", body)
		}
		w.Pair("Hasil pemeriksaan", c.Findings, body)
		w.Gap(4)
		w.Pair("Kesimpulan", map[string]string{"healthy": "Dalam keadaan sehat", "healthy_with_notes": "Sehat dengan catatan", "not_fit": "Tidak memenuhi syarat"}[c.Conclusion], body)
		if c.ConclusionNote != "" {
			w.Pair("Catatan", c.ConclusionNote, body)
		}
		w.Gap(6)
		w.Text(fmt.Sprintf("Surat keterangan ini berlaku selama %d (%s) hari sejak tanggal diterbitkan.", c.ValidDays, Terbilang(c.ValidDays)), body, 0)
	case *referral:
		w.Text("Kepada Yth. Sejawat Dokter", body, 0)
		w.Text(c.Unit+", "+c.Facility, pdf.Style{Size: 10.5, Bold: true}, 0)
		w.Gap(4)
		w.Text("Mohon pemeriksaan dan penanganan lebih lanjut terhadap pasien:", body, 0)
		w.Gap(4)
		patient()
		if c.Urgency != "" {
			w.Pair("Tingkat urgensi", map[string]string{"Routine": "Rutin", "Urgent": "Segera", "Emergency": "Gawat darurat"}[c.Urgency], body)
		}
		w.Pair("Diagnosis", c.Diagnosis, body)
		w.Pair("Ringkasan", c.Summary, body)
		if c.Therapy != "" {
			w.Pair("Terapi yang telah diberikan", c.Therapy, body)
		}
		w.Pair("Alasan rujukan", c.Reason, body)
		if c.IncludeLab {
			w.Pair("Lampiran", "Hasil laboratorium terlampir.", body)
		}
		w.Gap(6)
		w.Text("Atas perhatian dan kerja samanya diucapkan terima kasih.", body, 0)
	case *control:
		w.Text("Pasien berikut diminta untuk datang kembali untuk kontrol:", body, 0)
		w.Gap(4)
		patient()
		w.Pair("Tanggal", DateID(c.Date), body)
		w.Pair("Jam", c.Time+" WIB", body)
		w.Pair("Unit", c.Unit, body)
		w.Pair("Keperluan", c.Reason, body)
		if c.Instructions != "" {
			w.Pair("Pesan", c.Instructions, body)
		}
	}
	if d.Status == domain.StatusVoid && d.VoidedAt != nil {
		w.Gap(8)
		w.Text("Surat ini telah dibatalkan pada "+DateID(d.VoidedAt.In(s.zone).Format(domain.DateLayout))+".", pdf.Style{Size: 10, Bold: true}, 0)
	}
	if issued != "" {
		w.Gap(8)
		w.Aligned("Diterbitkan pada "+DateID(issued), pdf.Style{Size: 10}, 0, pdf.PageWidth-2*pdf.Margin, pdf.Right)
	}
	if d.Status == domain.StatusDraft {
		w.Gap(10)
		w.Text("Draf: belum ditandatangani dan belum berlaku.", pdf.Style{Size: 10, Bold: true}, 0)
	} else {
		signer := pdf.Practitioner{FullName: d.SignedBy}
		if d.Credentials != nil {
			signer.STR, signer.SIP = d.Credentials.STRNumber, d.Credentials.SIPNumber
		}
		pdf.SignatureBlock(w, signer, "Dokter pemeriksa")
		if d.Number != "" && d.Code != "" {
			w.Gap(12)
			w.Rule()
			line := fmt.Sprintf("Keaslian surat ini dapat diperiksa dengan nomor surat %s dan kode %s", d.Number, d.Code)
			if s.verifyURL != "" {
				line += " pada " + s.verifyURL
			}
			w.Text(line+".", pdf.Style{Size: 8.5, Gray: 0.25}, 0)
		}
	}
	name := "draf"
	if d.Number != "" {
		name = d.Number
	}
	return pdf.File{Name: pdf.FileName(strings.ToLower(labels[d.Type]), name), Data: doc.Bytes()}, nil
}

func ageSuffix(age string) string {
	if age == "" {
		return ""
	}
	return " (" + age + ")"
}
