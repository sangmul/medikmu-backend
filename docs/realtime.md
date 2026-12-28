# Realtime gateway (`/api/v1/ws`)

One WebSocket per client delivers events. It never carries a command that changes data: sending a message, booking, and every other
write still go through REST (idempotent), so a dropped socket never loses a message. The hub is in-process
(`internal/realtime`); with more than one API instance, a Redis pub/sub channel per user (`user:{id}`) replaces the fan-out inside
`Hub.Publish` and nothing else changes (not built yet: one instance today).

## Connecting
1. Browsers: `POST /api/v1/ws/tickets` (Bearer) returns `{ "ticket": "wst_…", "url": "wss://…/api/v1/ws?ticket=wst_…", "expires_in": 30 }`.
   A ticket works once and for 30 seconds, so the long-lived token never appears in a URL. Rate limited: 60 a minute per account (burst 30) and 300 a minute per client IP (burst 120); over the limit it answers 429 `rate_limited` with `Retry-After` (seconds).
2. Native clients may send `Authorization: Bearer` on the upgrade instead.
3. A request with an `Origin` header must carry one of `CORS_ALLOWED_ORIGINS`, else 403 `origin_not_allowed`. Requests without
   `Origin` (native apps) are allowed with a token.
4. Failures before the upgrade: 401 `unauthorized` (no or bad Bearer), 403 `origin_not_allowed`, 429 `rate_limited` (5 sockets
   per user already open). A ticket that is used, expired or unknown is accepted at the HTTP level and the socket is then closed with
   code 4401, because browsers cannot read the status of a failed upgrade.

## Frames
Text frames, UTF-8 JSON, one envelope per frame, at most 16 KiB. A server frame:
`{ "v": 1, "type": "message.new", "id": "evt_…", "ts": "2026-11-28T03:46:01Z", "data": { … } }`.
`id` is unique and increases within an instance: clients de-duplicate on it.

Server to client:

| type | data |
|---|---|
| `hello` | `user_id`, `facility_id` (null for a parent), `heartbeat_seconds` |
| `message.new` | the message of `GET /conversations/{id}/messages` plus `unread_count` of the recipient. Both participants get it (the sender's other devices too; `mine` tells them apart) |
| `message.read` | `conversation_id`, `reader_user_id`, `up_to_message_id`, `read_at` (to the sender) |
| `typing` | `conversation_id`, `user_id`, `typing` (relayed, never stored) |
| `presence` | `user_id`, `online`, `last_seen_at` (always null: no sharing preference exists yet). Only conversation counterparts get it; a new socket is told which counterparts are online |
| `booking.updated` | `booking_id`, `status` (the patient enum). Only to the account that booked. The queue position is `GET /bookings/{id}/queue` |
| `notification.created` | `id`, `category`, `title` (the generic title, never the notification's data) |
| `pong`, `error` (`code`, `message`) | answers to client frames |

Every frame, both ways, is one JSON text message `{"v":1,"type":"<type>","data":{...}}`; the fields listed here go inside `data`, and a client frame without `"v":1` is rejected.

Client to server: `ping`, `typing` (`conversation_id`, `typing`), `read` (`conversation_id`, optional `up_to_message_id`; the same
effect as `POST /conversations/{id}/read`). Sending messages over the socket is not supported. Subscription is implicit: the user's
own conversations, bookings and notifications.

`message.delivered` and `resync` are reserved and not emitted yet: a stored message is delivered by definition (`delivered_at` equals
`sent_at`), and there is no replay buffer, so clients catch up over REST after a reconnect.

## Heartbeat, limits, close codes
- The server pings every 25 s. A peer that has sent nothing (no pong, no frame) for 60 s is closed with 4408.
- 20 client frames a second, 16 KiB a frame (1009 when exceeded), 5 sockets per user.
- A socket that cannot keep up (64 queued frames) is closed with 1013 rather than blocking publishers.
- 1000 normal, 1012 server restart (reconnect with backoff), 4401 ticket invalid or expired, 4403 forbidden, 4408 idle, 4429 rate limited.

## Reconnect and catch-up
After a reconnect call `GET /conversations/{id}/messages?after=<last message id>` for open conversations, and `GET /bookings` and
`GET /notifications` as needed. Mobile in the background relies on push (FCM), not the socket.

## Privacy
Who hears an event is decided by the module that publishes it (the chat service resolves participants; bookings and notifications
publish to their owner), and the hub delivers only to the user ids it is given. A test connects a third user and checks they receive
nothing. Payloads hold ids, enums, generic titles and, for `message.new`, the text the recipient may already read over REST; no
medical values. Nothing about frames is logged beyond counts.
