package main

import (
	"context"
	"time"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	chatdomain "github.com/sangmul/medikmu-backend/internal/chat/domain"
	chathttp "github.com/sangmul/medikmu-backend/internal/chat/http"
	chatservice "github.com/sangmul/medikmu-backend/internal/chat/service"
	notificationsdomain "github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	realtimedomain "github.com/sangmul/medikmu-backend/internal/realtime/domain"
	realtimehttp "github.com/sangmul/medikmu-backend/internal/realtime/http"
	realtimeservice "github.com/sangmul/medikmu-backend/internal/realtime/service"
)

// chatEvents turns the chat module's events into frames of the realtime hub: a message to each participant, a read receipt to
// the sender. The payload of message.new is the message of GET /conversations/{id}/messages plus conversation_id and the
// recipient's unread count.
type chatEvents struct{ hub *realtimeservice.Hub }

var _ chatdomain.Events = chatEvents{}

func (e chatEvents) MessageNew(toUserID string, m chatdomain.Message, viewer string, unread int) {
	body := chathttp.MessageBody(m, viewer)
	body["unread_count"] = unread
	e.hub.Publish([]string{toUserID}, realtimedomain.EventMessageNew, body)
}

func (e chatEvents) MessageRead(toUserID, conversationID, readerUserID, upToMessageID string, at time.Time) {
	e.hub.Publish([]string{toUserID}, realtimedomain.EventMessageRead, map[string]any{"conversation_id": conversationID,
		"reader_user_id": readerUserID, "up_to_message_id": upToMessageID, "read_at": at.UTC().Format(time.RFC3339)})
}

// realtimeChat answers the socket's questions about conversations from the chat service, which decides who the participants are.
type realtimeChat struct{ svc *chatservice.Service }

var _ realtimehttp.Chat = realtimeChat{}

func (c realtimeChat) Counterpart(ctx context.Context, a authctx.Principal, id string) (string, error) {
	return c.svc.Counterpart(ctx, a, id)
}

func (c realtimeChat) Counterparts(ctx context.Context, a authctx.Principal) ([]string, error) {
	return c.svc.Counterparts(ctx, a)
}

func (c realtimeChat) MarkRead(ctx context.Context, a authctx.Principal, id, upTo string) error {
	_, err := c.svc.MarkRead(ctx, a, id, upTo)
	return err
}

// notificationEvents tells an online user that a notification arrived: id, kind and the generic title, never its data.
type notificationEvents struct{ hub *realtimeservice.Hub }

var _ notificationsdomain.Events = notificationEvents{}

func (e notificationEvents) Created(userID, id, kind, title string) {
	e.hub.Publish([]string{userID}, realtimedomain.EventNotification, map[string]any{"id": id, "category": kind, "title": title})
}

// bookingEvents tells the account that booked an appointment about its new status (booking.updated). The hub is set by main; the
// queue position is read with GET /bookings/{id}/queue.
type bookingEvents struct{ hub *realtimeservice.Hub }

var _ appointmentsdomain.BookingEvents = (*bookingEvents)(nil)

func (e *bookingEvents) BookingUpdated(userID, bookingID, status string) {
	if e.hub == nil {
		return
	}
	e.hub.Publish([]string{userID}, realtimedomain.EventBooking, map[string]any{"booking_id": bookingID, "status": status})
}
