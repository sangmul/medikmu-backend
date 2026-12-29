package config

import (
	"strings"
	"testing"
)

const goodTOTPKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func TestLoad_TOTPEncKey(t *testing.T) {
	prod := map[string]string{"APP_ENV": "production", "MAIL_DRIVER": "smtp", "SMTP_HOST": "smtp.example.com", "STORAGE_DRIVER": "s3",
		"S3_ENDPOINT": "https://s3.example.com", "S3_BUCKET": "b", "S3_ACCESS_KEY": "k", "S3_SECRET_KEY": "s"}
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"development may leave it empty", map[string]string{}, ""},
		{"production needs it", prod, "TOTP_ENC_KEY is required"},
		{"production with a key", merge(prod, map[string]string{"TOTP_ENC_KEY": goodTOTPKey}), ""},
		{"not hex", map[string]string{"TOTP_ENC_KEY": strings.Repeat("zz", 32)}, "64 hex"},
		{"wrong length", map[string]string{"TOTP_ENC_KEY": "00ff"}, "64 hex"},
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

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
