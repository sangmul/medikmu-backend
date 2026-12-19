# ADR 0008: `coder/websocket` for the realtime gateway

Status: accepted (Phase 3, #37). Date: 2026-12-19. The dependency was approved by the maintainer before it was added.

## Context
The gateway (`/api/v1/ws`) needs a WebSocket server. The standard library has none. CLAUDE.md asks us to ask before adding a
dependency. Options: `coder/websocket` (maintained, `context` aware, correct masking, fragmentation, ping/pong and close codes, no
transitive dependencies), `gorilla/websocket` (older API), or about 300 lines of RFC 6455 over `http.Hijacker`.

## Decision
`github.com/coder/websocket`, used only inside `internal/realtime/http`. Nothing else imports it, so replacing it touches one file.
The router's logging wrapper gained `Hijack` so an upgrade can pass through it.

## Consequences
- Hand-written protocol code on a health-data endpoint is avoided; framing bugs are the library's problem, not ours.
- The hub (`internal/realtime/service`) knows nothing about the library, so a Redis fan-out for several API instances replaces only
  `Hub.Publish`'s delivery, not the callers.
- A read whose context is cancelled closes the connection in this library. The gateway therefore never uses short read deadlines;
  idleness is tracked from pongs and frames (`4408`) instead.
