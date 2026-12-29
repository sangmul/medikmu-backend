# API conventions

The contract lives in `api/openapi.yaml`. Change it first.

## Basics
- Base path `/api/v1`. Breaking changes require `/api/v2`; additive changes do not.
- JSON, `snake_case` fields, UUID ids, RFC 3339 UTC timestamps, dates as `YYYY-MM-DD`.
- Plural nouns: `/patients`, `/patients/{id}/records`. Actions that are not CRUD use a verb sub-resource: `POST /visits/{id}/check-in`.
- Patient-scoped endpoints for the mobile app live under `/me/...`.

## Auth
- `Authorization: Bearer <access_token>`. Facility context comes from the token; switch with `POST /auth/switch-facility`.
- 401 = not authenticated, 403 = authenticated but not allowed.

## Errors
Always the same envelope; `code` is stable and machine-readable, `message` is user-facing Indonesian.

```json
{ "error": { "code": "invalid_credentials", "message": "Email atau kata sandi salah." } }
```

| Status | When |
|---|---|
| 400 | malformed request (`invalid_request`) |
| 401 / 403 | auth (`unauthorized`, `forbidden`) |
| 404 | not found, or not visible to the caller |
| 409 | conflict (`slot_taken`) |
| 422 | validation failed (field errors in `error.details`) |
| 429 | rate limited |
| 500 | `internal_error` (never leak internals) |

`error.details` is an object. For 422 it maps a field name to a reason string. Other codes carry their own shape and the
values may be numbers or arrays, so do not assume strings: `checks_stop` has `details.checks` (array of
`{id, level, title, text}`), `insufficient_stock` has `details.shortages` (array of `{product_id, name, need, have}`) on the
pharmacy endpoints or `details.have` and `details.unit` on single-medicine endpoints, `stock_changed` has `details.shortages`.

## Pagination
Cursor-based: `?limit=20&cursor=<opaque>` → `{ "data": [...], "next_cursor": "..." | null }`.

## Money
- Integer rupiah (IDR): no decimals, never floats. Currency is always IDR and is not a field.
- Plain field names (`amount`, `price`, `unit_price`, `total`, `fee_in_person`); no `_idr` suffix.

## Enums
- Enum values on the wire are `snake_case` (`in_room`, `back_from_lab`), never hyphenated. Clients map them for display.

## Weekdays
- ISO numbering: `1 = Monday ... 7 = Sunday`. (Not JavaScript's `Date.getDay()`, where Sunday is 0.)

## Idempotency
Create endpoints that must not duplicate (bookings, payments, appointments, stock receipts) accept the
`Idempotency-Key` header (a client-generated UUID, max 64 chars).
- **Scope:** per authenticated user + HTTP method + path.
- **Retention:** 24 hours, then the key is forgotten.
- **Same key, same body:** the original response (status and body) is replayed; nothing is created twice.
- **Same key, different body:** `422 idempotency_conflict`.
- Requests still in flight with the same key get `409 request_in_progress`.
- Endpoints that support it say so in the spec (`parameters: - $ref: "#/components/parameters/IdempotencyKey"`).

## Cross-facility reads
Every tenant query filters by the caller's facility. Two deliberate exceptions exist, and only these:
1. **Pharmacy hand-off:** a clinic sends a prescription to a pharmacy that is a different facility.
2. **Patient app:** a person reads their own data across facilities (`/me/...`).

Pattern: the cross-facility read lives in a dedicated service method named `...ForRecipient` / `...ForSelf`, never in
the normal facility-scoped method. It selects an explicit, minimal column set, authorizes by the *relationship*
(prescription addressed to this pharmacy; record belongs to the caller's linked patient), and writes an `audit_logs` row.
Each such method needs an isolation test: what the other side can read, and nothing more. See
[ADR 0005](adr/0005-shared-conventions-and-facility-kinds.md).

## Shared changes to existing modules
Facility kinds, timezone, licence numbers, `GET /me` facility names and roles are tracked in the facilities issue and
ADR 0005.

## Versioning of clients
Generate typed clients from the spec: Dart (`openapi-generator`) for mobile, TypeScript (`openapi-typescript`) for web.
