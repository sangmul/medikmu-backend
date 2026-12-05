package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
	"github.com/sangmul/medikmu-backend/internal/platform/push"
)

// Run starts the in-process delivery workers and blocks until ctx ends. Notifications queued by Notify are delivered
// according to the recipient's preferences; the in-app row exists regardless.
func (s *Service) Run(ctx context.Context, workers int) {
	if workers < 1 {
		workers = 2
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case n := <-s.jobs:
					s.Deliver(ctx, n)
				}
			}
		}()
	}
	wg.Wait()
}

// channels says how a notification may be delivered, from the recipient's preferences. Security alerts are always
// delivered; "system" cannot be turned off for patients.
type channels struct{ push, email bool }

func (s *Service) plan(ctx context.Context, n domain.Notification) (channels, domain.PatientPrefs, error) {
	if n.FacilityID != "" {
		p, ok, err := s.store.StaffPrefs(ctx, n.UserID)
		if err != nil {
			return channels{}, domain.PatientPrefs{}, err
		}
		if !ok {
			p = domain.DefaultStaffPrefs()
		}
		allowed := true
		switch n.Kind {
		case domain.KindAppointmentRequest:
			allowed = p.AppointmentRequests
		case domain.KindAbnormalLab:
			allowed = p.AbnormalLabs
		case domain.KindMessage:
			allowed = p.Messages
		}
		mailKind := n.Kind == domain.KindAppointmentRequest || n.Kind == domain.KindAbnormalLab || n.Kind == domain.KindSecurityAlert
		return channels{push: allowed, email: allowed && mailKind}, domain.PatientPrefs{}, nil
	}
	p, ok, err := s.store.PatientPrefs(ctx, n.UserID)
	if err != nil {
		return channels{}, domain.PatientPrefs{}, err
	}
	if !ok {
		p = domain.DefaultPatientPrefs()
	}
	cat := p.Categories[n.Kind]
	pushOK := (p.Push && cat.Push) || n.Kind == domain.KindSystem
	return channels{push: pushOK, email: p.Email}, p, nil
}

// PushMessage builds the push for one device. It carries a static title and routing ids only: no name, diagnosis or
// result value can reach the provider.
func PushMessage(n domain.Notification, token string) push.Message {
	return push.Message{Token: token, Title: PushTitle(n), Body: "Buka aplikasi untuk melihat detail.",
		Data: map[string]string{"kind": n.Kind, "notification_id": n.ID}}
}

// Deliver sends a notification by push and e-mail as the recipient's preferences allow. Failures are logged by id and
// never returned: the in-app notification already exists.
func (s *Service) Deliver(ctx context.Context, n domain.Notification) {
	ch, prefs, err := s.plan(ctx, n)
	if err != nil {
		slog.Error("notification delivery plan failed", "notification_id", n.ID, "error", err)
		return
	}
	if ch.push {
		devices, err := s.store.Devices(ctx, n.UserID)
		if err != nil {
			slog.Error("list devices failed", "notification_id", n.ID, "error", err)
		}
		for _, d := range devices {
			if n.FacilityID == "" && n.Kind != domain.KindSystem && prefs.QuietEnabled && s.inQuietHours(prefs, d.Timezone) {
				continue
			}
			s.sendPush(ctx, n, d)
		}
	}
	if ch.email && s.mail != nil {
		s.sendEmail(ctx, n)
	}
}

func (s *Service) sendPush(ctx context.Context, n domain.Notification, d domain.Device) {
	msg := PushMessage(n, d.Token)
	var err error
	for attempt := 0; ; attempt++ {
		if err = s.push.Send(ctx, msg); err == nil {
			return
		}
		if errors.Is(err, push.ErrUnregistered) {
			if rerr := s.store.RemoveToken(ctx, d.Token); rerr != nil {
				slog.Error("remove rejected push token failed", "device_id", d.ID, "error", rerr)
			}
			return
		}
		if attempt >= len(s.backoff) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.backoff[attempt]):
		}
	}
	slog.Error("push delivery failed", "notification_id", n.ID, "device_id", d.ID, "error", err)
}

func (s *Service) sendEmail(ctx context.Context, n domain.Notification) {
	to, err := s.store.RecipientEmail(ctx, n.UserID)
	if err != nil || to == "" {
		return
	}
	body := PushTitle(n) + "\n\nBuka Medikmu untuk melihat detailnya."
	if err := s.mail.Send(ctx, mailer.Message{To: to, Subject: "Notifikasi Medikmu: " + PushTitle(n), Body: body}); err != nil {
		slog.Error("notification e-mail failed", "notification_id", n.ID, "error", err)
	}
}

// inQuietHours reports whether now is inside the quiet window in the device's timezone (Asia/Jakarta when unknown).
func (s *Service) inQuietHours(p domain.PatientPrefs, tz string) bool {
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc = time.FixedZone("WIB", 7*3600)
	}
	now := s.now().In(loc)
	cur := now.Hour()*60 + now.Minute()
	from, to := minutes(p.QuietFrom), minutes(p.QuietTo)
	switch {
	case from == to:
		return false
	case from < to:
		return cur >= from && cur < to
	default: // wraps midnight, e.g. 22:00-06:00
		return cur >= from || cur < to
	}
}

func minutes(hhmm string) int {
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		return 0
	}
	return t.Hour()*60 + t.Minute()
}
