// Package domain holds the realtime gateway's constants and types (#37). The gateway only delivers: sending and every
// authoritative change still go through REST, so a dropped socket never loses data. Payloads never carry message text beyond what
// REST returns to the same participant, and never medical values.
package domain

import (
	"errors"
	"time"
)

// Protocol limits (docs/realtime.md).
const (
	Version          = 1
	MaxFrameBytes    = 16 << 10
	MaxConnsPerUser  = 5
	HeartbeatSeconds = 25
	IdleTimeout      = 60 * time.Second
	TicketTTL        = 30 * time.Second
	FramesPerSecond  = 20
	SendBuffer       = 64
)

// WebSocket close codes.
const (
	CloseNormal       = 1000
	CloseRestart      = 1012
	CloseSlowConsumer = 1013
	CloseUnauthorized = 4401
	CloseForbidden    = 4403
	CloseIdle         = 4408
	CloseRateLimited  = 4429
)

// Event types.
const (
	EventHello        = "hello"
	EventMessageNew   = "message.new"
	EventMessageRead  = "message.read"
	EventDelivered    = "message.delivered"
	EventTyping       = "typing"
	EventPresence     = "presence"
	EventBooking      = "booking.updated"
	EventNotification = "notification.created"
	EventError        = "error"
	EventResync       = "resync"
	EventPong         = "pong"
)

// Client frame types.
const (
	FramePing   = "ping"
	FrameTyping = "typing"
	FrameRead   = "read"
)

// ErrTooManyConnections is returned when a user already has MaxConnsPerUser sockets open.
var ErrTooManyConnections = errors.New("too many connections")
