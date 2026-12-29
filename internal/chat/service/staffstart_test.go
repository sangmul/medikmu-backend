package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/chat/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	fFac     = "11111111-1111-1111-1111-111111111111"
	fDocUser = "22222222-2222-2222-2222-222222222222"
	fPatient = "33333333-3333-3333-3333-333333333333"
	fAcct    = "44444444-4444-4444-4444-444444444444"
	fMember  = "55555555-5555-5555-5555-555555555555"
	fProfile = "66666666-6666-6666-6666-666666666666"
)

type fakeStore struct {
	domain.Store
	existing bool
	got      domain.Conversation
}

func (f *fakeStore) GetOrCreate(_ context.Context, c domain.Conversation) (domain.Conversation, bool, error) {
	f.got = c
	c.ID = "77777777-7777-7777-7777-777777777777"
	return c, !f.existing, nil
}

type fakeDocs struct{}

func (fakeDocs) DoctorOf(_ context.Context, f, u string) (domain.Doctor, error) {
	return domain.Doctor{ProfileID: fProfile, UserID: u, FacilityID: f}, nil
}

type fakeAccounts struct{ found bool }

func (a fakeAccounts) AccountOf(_ context.Context, _, _ string) (string, string, bool, error) {
	return fAcct, fMember, a.found, nil
}

type fakeVisits struct {
	ok    bool
	since time.Time
}

func (v *fakeVisits) HasVisitSince(_ context.Context, _, _, _ string, since time.Time) (bool, error) {
	v.since = since
	return v.ok, nil
}

type fakeAudit struct{ entries []audit.Entry }

func (f *fakeAudit) Record(_ context.Context, e audit.Entry) error {
	f.entries = append(f.entries, e)
	return nil
}

type fakeNotifier struct{ notices []domain.Notice }

func (f *fakeNotifier) NewMessage(_ context.Context, n domain.Notice) error {
	f.notices = append(f.notices, n)
	return nil
}

func TestStartAsStaff(t *testing.T) {
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	doctor := authctx.Principal{UserID: fDocUser, FacilityID: fFac, Role: "doctor"}
	tests := []struct {
		name        string
		who         authctx.Principal
		patientID   string
		account     bool
		visit       bool
		existing    bool
		wantErr     error
		wantCreated bool
		wantAudit   int
		wantNotice  int
	}{
		{name: "doctor creates", who: doctor, patientID: fPatient, account: true, visit: true, wantCreated: true, wantAudit: 1, wantNotice: 1},
		{name: "idempotent returns existing, no second notice", who: doctor, patientID: fPatient, account: true, visit: true, existing: true, wantAudit: 1},
		{name: "no app account", who: doctor, patientID: fPatient, visit: true, wantErr: domain.ErrNoPatientAccount},
		{name: "no recent booking", who: doctor, patientID: fPatient, account: true, wantErr: domain.ErrNoRecentBooking},
		{name: "nurse refused", who: authctx.Principal{UserID: fDocUser, FacilityID: fFac, Role: "nurse"}, patientID: fPatient, account: true, visit: true, wantErr: domain.ErrForbidden},
		{name: "admin refused", who: authctx.Principal{UserID: fDocUser, FacilityID: fFac, Role: "admin"}, patientID: fPatient, account: true, visit: true, wantErr: domain.ErrForbidden},
		{name: "patient account refused", who: authctx.Principal{UserID: fAcct}, patientID: fPatient, account: true, visit: true, wantErr: domain.ErrForbidden},
		{name: "malformed patient id", who: doctor, patientID: "nope", account: true, visit: true, wantErr: domain.ErrPatientNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, au, nt, vis := &fakeStore{existing: tc.existing}, &fakeAudit{}, &fakeNotifier{}, &fakeVisits{ok: tc.visit}
			svc := New(st, nil, nil, nil, au, WithClock(func() time.Time { return now }), WithNotifier(nt),
				WithStaffStart(fakeDocs{}, fakeAccounts{found: tc.account}, vis))
			c, created, err := svc.StartAsStaff(context.Background(), tc.who, tc.patientID)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(au.entries) != tc.wantAudit || len(nt.notices) != tc.wantNotice {
				t.Fatalf("audit=%d notices=%d, want %d and %d", len(au.entries), len(nt.notices), tc.wantAudit, tc.wantNotice)
			}
			if tc.wantErr != nil {
				return
			}
			if created != tc.wantCreated {
				t.Fatalf("created = %v", created)
			}
			if want := now.Add(-90 * 24 * time.Hour); !vis.since.Equal(want) {
				t.Fatalf("window starts %v, want %v", vis.since, want)
			}
			if st.got.PatientUserID != fAcct || st.got.MemberID != fMember || st.got.DoctorProfileID != fProfile || st.got.DoctorUserID != fDocUser || st.got.FacilityID != fFac {
				t.Fatalf("conversation = %+v", st.got)
			}
			if e := au.entries[0]; e.Action != "conversation.start" || e.PatientID != fPatient || e.ActorID != fDocUser || e.FacilityID != fFac || e.ResourceID != c.ID {
				t.Fatalf("audit = %+v", e)
			}
			if tc.wantNotice == 1 && nt.notices[0].ToUserID != fAcct {
				t.Fatalf("notice to %q", nt.notices[0].ToUserID)
			}
		})
	}
}

func TestStartAsStaffNeedsWiring(t *testing.T) {
	svc := New(&fakeStore{}, nil, nil, nil, &fakeAudit{})
	_, _, err := svc.StartAsStaff(context.Background(), authctx.Principal{UserID: fDocUser, FacilityID: fFac, Role: "doctor"}, fPatient)
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
}
