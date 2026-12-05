package config

import "testing"

func TestLoad_MailDriver(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://x", "JWT_SECRET": goodSecret}
	tests := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"log in development", map[string]string{"APP_ENV": "development"}, false},
		{"log in production would drop reset codes", map[string]string{"APP_ENV": "production", "MAIL_DRIVER": "log"}, true},
		{"smtp needs a host", map[string]string{"MAIL_DRIVER": "smtp"}, true},
		{"smtp with host", map[string]string{"APP_ENV": "production", "TOTP_ENC_KEY": goodTOTPKey, "MAIL_DRIVER": "smtp", "SMTP_HOST": "smtp.example.com", "STORAGE_DRIVER": "s3", "S3_ENDPOINT": "https://s3.example.com", "S3_BUCKET": "b", "S3_ACCESS_KEY": "k", "S3_SECRET_KEY": "s"}, false},
		{"local storage is not allowed in production", map[string]string{"APP_ENV": "production", "MAIL_DRIVER": "smtp", "SMTP_HOST": "smtp.example.com"}, true},
		{"s3 needs credentials", map[string]string{"STORAGE_DRIVER": "s3"}, true},
		{"unknown storage driver", map[string]string{"STORAGE_DRIVER": "ftp"}, true},
		{"unknown driver", map[string]string{"MAIL_DRIVER": "pigeon"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			for k, v := range tt.env {
				env[k] = v
			}
			setEnv(t, env)
			if _, err := Load(); (err != nil) != tt.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
		})
	}
}
