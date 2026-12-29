package config

import (
	"strings"
	"testing"
)

func TestLoad_TaxEncKey(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"optional", map[string]string{}, ""},
		{"a good key", map[string]string{"TAX_ENC_KEY": goodTOTPKey}, ""},
		{"not hex", map[string]string{"TAX_ENC_KEY": strings.Repeat("zz", 32)}, "TAX_ENC_KEY must be 64 hex"},
		{"wrong length", map[string]string{"TAX_ENC_KEY": "00ff"}, "TAX_ENC_KEY must be 64 hex"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, merge(map[string]string{"DATABASE_URL": "postgres://x", "JWT_SECRET": goodSecret}, tt.env))
			_, err := Load()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}
