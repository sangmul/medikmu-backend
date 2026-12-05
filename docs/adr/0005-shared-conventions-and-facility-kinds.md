# ADR 0005: Shared API conventions, facility kinds and cross-facility reads

- Status: accepted
- Date: 2026-12-05

## Context
The web and mobile specs were written independently and disagreed on money naming, enum casing, weekday numbering and
idempotency. Some also assume changes to facilities and `/me`, and two features read across facility boundaries.

## Decision
- Money is integer rupiah with plain field names; enums are snake_case; weekdays are ISO 1-7.
- `Idempotency-Key` semantics are defined once in `docs/api-conventions.md` and in the spec (`IdempotencyKey` parameter,
  `idempotency_conflict` / `request_in_progress` errors).
- Facility kinds become `solo_doctor`, `clinic`, `hospital`, `pharmacy`.
- Cross-facility reads are allowed only for the pharmacy hand-off and the patient app, through dedicated service methods
  that authorize by relationship, return a minimal column set, write an audit row, and have an isolation test.
- Roles: no `finance` screens exist yet, so the role stays but gains no endpoints. A `radiographer` role is added when
  the inpatient radiology issue is built (Phase 5), not now.
- Overlaps are built once: files, notifications/device tokens, password reset + OTP, `GET /medicines`, doctors/slots.

## Consequences
- Module issues rename `*_idr` fields and use snake_case enum values.
- Each cross-facility method is a reviewed, tested exception rather than a pattern copied freely.
