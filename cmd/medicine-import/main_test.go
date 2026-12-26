package main

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	ok := `[{"code":"PARACETAMOL_SYR_120","indications":"Fever.","pregnancy_category":"B","source":"Fornas"}]`
	cases := []struct {
		name, in, wantErr string
	}{
		{"valid", ok, ""},
		{"empty list", `[]`, "no records"},
		{"unknown field (dosing table)", `[{"code":"A","source":"x","dose_table":[1]}]`, "unknown field"},
		{"missing source", `[{"code":"A"}]`, "source"},
		{"bad code", `[{"code":"a b","source":"x"}]`, "code"},
		{"bad pregnancy category", `[{"code":"A","source":"x","pregnancy_category":"Z"}]`, "pregnancy_category"},
		{"duplicate", `[{"code":"A","source":"x"},{"code":"A","source":"x"}]`, "duplicate"},
		{"blank interaction note", `[{"code":"A","source":"x","interactions":[{"with":"Alcohol","note":" "}]}]`, "interactions[0]"},
		{"not json", `nope`, "parse file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			items, err := Parse([]byte(c.in))
			if c.wantErr == "" {
				if err != nil || len(items) != 1 {
					t.Fatalf("items=%v err=%v", items, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}
