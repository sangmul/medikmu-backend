// Command api is the Medikmu HTTP API server.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sangmul/medikmu-backend/api"
	authhttp "github.com/sangmul/medikmu-backend/internal/auth/http"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	facilitieshttp "github.com/sangmul/medikmu-backend/internal/facilities/http"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	familyhttp "github.com/sangmul/medikmu-backend/internal/family/http"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	patientsstore "github.com/sangmul/medikmu-backend/internal/patients/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	var mail mailer.Mailer = mailer.Log{LogBody: cfg.Env == "development"}
	if cfg.MailDriver == "smtp" {
		mail = mailer.SMTP{Host: cfg.SMTPHost, Port: cfg.SMTPPort, User: cfg.SMTPUser, Pass: cfg.SMTPPass, From: cfg.MailFrom}
	}

	authSvc, err := authservice.New(authstore.New(pool), authservice.Config{
		JWTSecret:  []byte(cfg.JWTSecret),
		Issuer:     cfg.JWTIssuer,
		AccessTTL:  cfg.AccessTTL,
		RefreshTTL: cfg.RefreshTTL,
		Mailer:     mail,
	})
	if err != nil {
		return err
	}

	// Credential endpoints: 20 requests/minute per client IP on average, bursts of 10.
	authLimiter := httpx.NewLimiter(20, 10)
	// Endpoints that send e-mail: 5 per hour per client IP (the per-e-mail limit is in the service).
	codeLimiter := httpx.NewHourlyLimiter(5)

	auditor := audit.NewPostgres(pool)
	mounts := []httpx.Mount{
		httpx.Readyz(pool.Ping),
		familyhttp.New(familyservice.New(familystore.New(pool)), authSvc.VerifyAccessToken).Mount,
		facilitieshttp.New(
			facilitiesservice.New(facilitiesstore.New(pool), auditor, facilitiesservice.WithMailer(mail, cfg.WebBaseURL)),
			authSvc.VerifyAccessToken,
		).Mount,
		authhttp.New(authSvc,
			authhttp.WithRateLimit(authLimiter.Middleware(cfg.TrustProxy)),
			authhttp.WithCodeRateLimit(codeLimiter.Middleware(cfg.TrustProxy)),
			authhttp.WithTrustProxy(cfg.TrustProxy),
		).Mount,
		patientshttp.New(
			patientsservice.New(patientsstore.New(pool), auditor),
			authSvc.VerifyAccessToken,
		).Mount,
	}
	if cfg.Env != "production" {
		mounts = append(mounts, api.Mount) // /docs and /openapi.yaml
	}

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpx.NewRouter(cfg, mounts...),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", cfg.HTTPAddr, "env", cfg.Env)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
