package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Static, data-free texts. The same titles are used for push, so a push never carries a name or a value.
var staffTitles = map[string]string{
	domain.KindAbnormalLab: "Hasil lab abnormal", domain.KindAppointmentRequest: "Permintaan janji temu baru",
	domain.KindMessage: "Pesan baru", domain.KindSecurityAlert: "Peringatan keamanan", domain.KindDocument: "Dokumen baru",
	domain.KindBilling: "Pembaruan tagihan", domain.KindSystem: "Pemberitahuan",
}

var patientTitles = map[string]string{
	domain.KindVisit: "Pengingat kunjungan", domain.KindLab: "Hasil lab sudah tersedia", domain.KindMedicine: "Pengingat obat",
	domain.KindVaccine: "Imunisasi jatuh tempo", domain.KindChat: "Pesan baru", domain.KindKIA: "Pengingat KIA", domain.KindSystem: "Pemberitahuan",
}

var staffPaths = map[string]string{
	domain.KindAbnormalLab: "/lab-results", domain.KindAppointmentRequest: "/appointments", domain.KindMessage: "/messages",
	domain.KindSecurityAlert: "/settings/security", domain.KindDocument: "/documents", domain.KindBilling: "/billing", domain.KindSystem: "/",
}

var securityReasons = map[string]string{ //nolint:gosec // display texts, not credentials
	"sign_in_blocked": "Percobaan masuk gagal diblokir", "new_device": "Masuk dari perangkat baru", "password_changed": "Kata sandi diubah",
	"two_factor_enabled": "Verifikasi dua langkah diaktifkan", "two_factor_disabled": "Verifikasi dua langkah dimatikan",
}

// systemReasons are the detail lines of staff "system" notifications, by data.reason.
var systemReasons = map[string]string{"licence_changed": "Nomor izin praktik seorang tenaga kesehatan diubah dan perlu diverifikasi",
	"prescription_returned": "Apotek mengembalikan sebuah resep dan perlu direvisi"}

// PushTitle is the generic push title for a notification: static text by kind, never data.
func PushTitle(n domain.Notification) string {
	if n.FacilityID != "" {
		return staffTitles[n.Kind]
	}
	return patientTitles[n.Kind]
}

type renderer struct {
	ctx      context.Context
	resolver Resolver
	who      authctx.Principal
	names    map[string]string
}

func newRenderer(ctx context.Context, r Resolver, who authctx.Principal) *renderer {
	return &renderer{ctx: ctx, resolver: r, who: who, names: map[string]string{}}
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func count(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func (r *renderer) patientName(id string) string {
	if r.resolver == nil || id == "" {
		return ""
	}
	key := "p:" + id
	if n, ok := r.names[key]; ok {
		return n
	}
	n, _ := r.resolver.PatientName(r.ctx, r.who.FacilityID, id)
	r.names[key] = n
	return n
}

func (r *renderer) memberName(id string) string {
	if r.resolver == nil || id == "" {
		return ""
	}
	key := "f:" + id
	if n, ok := r.names[key]; ok {
		return n
	}
	n, _ := r.resolver.FamilyMemberName(r.ctx, r.who.UserID, id)
	r.names[key] = n
	return n
}

func (r *renderer) staff(n domain.Notification) StaffItem {
	it := StaffItem{ID: n.ID, Kind: n.Kind, Title: staffTitles[n.Kind], LinkPath: staffPaths[n.Kind],
		ResourceType: str(n.Data, "resource_type"), ResourceID: str(n.Data, "resource_id"), Read: n.ReadAt != nil, CreatedAt: n.CreatedAt}
	switch n.Kind {
	case domain.KindAbnormalLab:
		it.Detail = "Ada hasil lab yang perlu ditinjau"
		if name := r.patientName(str(n.Data, "patient_id")); name != "" {
			it.Detail = name
		}
	case domain.KindMessage:
		it.Detail = "Ada pesan yang belum dibaca"
		if name := r.patientName(str(n.Data, "patient_id")); name != "" {
			it.Detail = name
		}
	case domain.KindAppointmentRequest:
		if c := count(n.Data, "count"); c > 1 {
			it.Title = fmt.Sprintf("%d permintaan janji temu", c)
		}
		it.Detail = "Orang tua menunggu balasan"
	case domain.KindSecurityAlert:
		it.Detail = "Periksa aktivitas akun Anda"
		if d, ok := securityReasons[str(n.Data, "reason")]; ok {
			it.Detail = d
		}
	case domain.KindSystem:
		if d, ok := systemReasons[str(n.Data, "reason")]; ok {
			it.Detail = d
		}
	case domain.KindDocument:
		it.Detail = "Ada dokumen yang perlu dilihat"
	case domain.KindBilling:
		it.Detail = "Ada pembaruan tagihan"
	}
	return it
}

func (r *renderer) patient(n domain.Notification) PatientItem {
	body := "Buka aplikasi untuk melihat detail"
	if name := r.memberName(n.FamilyMemberID); name != "" {
		body = "Untuk " + name
	}
	return PatientItem{ID: n.ID, Category: n.Kind, Title: patientTitles[n.Kind], Body: body, FamilyMemberID: n.FamilyMemberID,
		TargetType: n.TargetType, TargetID: n.TargetID, ReadAt: n.ReadAt, CreatedAt: n.CreatedAt}
}
