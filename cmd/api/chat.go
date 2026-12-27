package main

import (
	"context"
	"errors"

	appsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	chatdomain "github.com/sangmul/medikmu-backend/internal/chat/domain"
	directorydomain "github.com/sangmul/medikmu-backend/internal/directory/domain"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	labsdomain "github.com/sangmul/medikmu-backend/internal/labs/domain"
	labsservice "github.com/sangmul/medikmu-backend/internal/labs/service"
	linksservice "github.com/sangmul/medikmu-backend/internal/links/service"
	notificationsdomain "github.com/sangmul/medikmu-backend/internal/notifications/domain"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// chatMessageAttachedType is the files module's attached_to_type of a chat attachment; the chat service decides who reads it.
const chatMessageAttachedType = "chat_message"

// chatDoctors resolves the public doctor id of the directory.
type chatDoctors struct{ svc *directoryservice.Service }

var _ chatdomain.Doctors = chatDoctors{}

func (d chatDoctors) Bookable(ctx context.Context, profileID string) (chatdomain.Doctor, error) {
	doc, err := d.svc.Bookable(ctx, profileID)
	if errors.Is(err, directorydomain.ErrNotFound) {
		return chatdomain.Doctor{}, chatdomain.ErrDoctorNotFound
	}
	if err != nil {
		return chatdomain.Doctor{}, err
	}
	return chatdomain.Doctor{ProfileID: doc.ID, UserID: doc.UserID, FacilityID: doc.Facility.ID, Name: doc.Name}, nil
}

// chatStaffDoctors resolves the calling doctor's directory profile, listed or not.
type chatStaffDoctors struct{ svc *directoryservice.Service }

var _ chatdomain.StaffDoctors = chatStaffDoctors{}

func (d chatStaffDoctors) DoctorOf(ctx context.Context, facilityID, userID string) (chatdomain.Doctor, error) {
	doc, err := d.svc.ByUser(ctx, facilityID, userID)
	if errors.Is(err, directorydomain.ErrNotFound) {
		return chatdomain.Doctor{}, chatdomain.ErrDoctorNotFound
	}
	if err != nil {
		return chatdomain.Doctor{}, err
	}
	return chatdomain.Doctor{ProfileID: doc.ID, UserID: doc.UserID, FacilityID: doc.Facility.ID, Name: doc.Name}, nil
}

// chatMembers is the access rule: the family member must be the caller's.
type chatMembers struct{ family *familyservice.Service }

var _ chatdomain.Members = chatMembers{}

func (m chatMembers) Member(ctx context.Context, userID, memberID string) (chatdomain.Member, error) {
	mem, err := m.family.Get(ctx, authctx.Principal{UserID: userID}, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return chatdomain.Member{}, chatdomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return chatdomain.Member{}, err
	}
	return chatdomain.Member{ID: mem.ID, Name: mem.FullName}, nil
}

// chatBookings is the rule for opening a chat: a booking with the doctor that is not cancelled. The directory's public doctor
// id is resolved to (facility, user) first.
type chatBookings struct {
	appointments *appsservice.Service
	directory    *directoryservice.Service
}

var _ chatdomain.Bookings = chatBookings{}

func (b chatBookings) HasBooking(ctx context.Context, userID, memberID, doctorProfileID string) (bool, error) {
	d, err := b.directory.Bookable(ctx, doctorProfileID)
	if errors.Is(err, directorydomain.ErrNotFound) {
		return false, chatdomain.ErrDoctorNotFound
	}
	if err != nil {
		return false, err
	}
	return b.appointments.HasBookingWith(ctx, userID, memberID, d.Facility.ID, d.UserID)
}

// chatFiles adapts the files service to chat's Files port.
type chatFiles struct{ svc *filesservice.Service }

var _ chatdomain.Files = chatFiles{}

func (f chatFiles) Uploaded(ctx context.Context, userID, fileID string) (chatdomain.FileInfo, bool, error) {
	file, err := f.svc.Uploaded(ctx, authctx.Principal{UserID: userID}, fileID)
	if err != nil {
		if notFound(err) {
			return chatdomain.FileInfo{}, false, nil
		}
		return chatdomain.FileInfo{}, false, err
	}
	return chatdomain.FileInfo{ID: file.ID, Purpose: file.Purpose, ContentType: file.ContentType, SizeBytes: file.SizeBytes}, true, nil
}

func (f chatFiles) Attach(ctx context.Context, userID, fileID, messageID string) error {
	return f.svc.Attach(ctx, userID, fileID, chatMessageAttachedType, messageID)
}

// chatLabs tells whether a lab result belongs to the member's record at the facility.
type chatLabs struct {
	labs  *labsservice.Service
	links *linksservice.Service
}

var _ chatdomain.Labs = chatLabs{}

func (l chatLabs) OwnsResult(ctx context.Context, userID, memberID, facilityID, resultID string) (bool, error) {
	views, err := l.links.List(ctx, authctx.Principal{UserID: userID}, memberID)
	if err != nil {
		return false, err
	}
	for _, v := range views {
		if v.FacilityID != facilityID {
			continue
		}
		_, err := l.labs.PatientResult(ctx, v.FacilityID, v.PatientID, resultID)
		if errors.Is(err, labsdomain.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// chatNotices tells the other side about a new message: ids only, never the text.
type chatNotices struct{ svc *notificationsservice.Service }

var _ chatdomain.Notifier = chatNotices{}

func (n chatNotices) NewMessage(ctx context.Context, x chatdomain.Notice) error {
	if n.svc == nil {
		return nil
	}
	e := notificationsdomain.Event{UserID: x.ToUserID, FacilityID: x.FacilityID, Kind: notificationsdomain.KindChat, FamilyMemberID: x.MemberID,
		TargetType: "conversation", TargetID: x.ConversationID, DedupeKey: "chat:" + x.ConversationID, Data: map[string]any{"conversation_id": x.ConversationID}}
	if x.FacilityID != "" {
		e.Kind, e.FamilyMemberID = notificationsdomain.KindMessage, ""
	}
	return n.svc.Notify(ctx, e)
}
