package domain

import "testing"

func TestLicenceKindOf(t *testing.T) {
	for _, c := range []struct{ kind, class, want string }{
		{"solo_doctor", "", KindDoctor},
		{"hospital", "", KindHospital},
		{"pharmacy", "", KindPharmacy},
		{"clinic", "bersama", KindBersama},
		{"clinic", "pratama", KindPratama},
		{"clinic", "utama", KindUtama},
		{"clinic", "", KindPratama},
	} {
		if got := LicenceKindOf(c.kind, c.class); got != c.want {
			t.Errorf("LicenceKindOf(%q, %q) = %q, want %q", c.kind, c.class, got, c.want)
		}
	}
	for k, want := range map[string]int64{KindDoctor: 2_000_000, KindBersama: 3_000_000, KindPratama: 4_000_000, KindUtama: 5_000_000, KindPharmacy: 3_000_000, KindHospital: 8_000_000} {
		if Licences[k].Price != want {
			t.Errorf("price of %s = %d", k, Licences[k].Price)
		}
	}
}
