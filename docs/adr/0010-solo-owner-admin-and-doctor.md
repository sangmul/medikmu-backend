# 0010. The owner of a solo practice holds two memberships and picks the acting role

Status: accepted (issue #164, decision of 2026-12-27: "two memberships plus a per-facility role choice for solo practices")

## Context
The creator of a `solo_doctor` facility got one `admin` membership, while every clinical endpoint is `doctor`-only. A solo doctor could not
prescribe, set the signing PIN, appear in `GET /doctors`, take bookings or issue letters. Roles are compared in about 275 places and the
access token carries one role, so changing every comparison to "has role X" was rejected as the widest and riskiest option; making the owner
`doctor` only would have hidden team, settings and billing.

## Decision
- The creator of a solo practice has **two memberships** in it, `admin` and `doctor`. Every membership-based lookup (doctor directory,
  schedule, bookings, dashboard doctor list, doctor fees) therefore finds them as a doctor without special cases.
- A **session acts as one role**. The token and every `who.Role` check are unchanged. `POST /auth/switch-facility` takes an optional `role`
  (`admin` or `doctor`) next to `facility_id`; without it the default is `admin` when held, so existing clients behave as before. The choice
  is stored on the refresh token (`refresh_tokens.role`, only when the user holds more than one role in that facility) and survives
  `/auth/refresh`. A role the user does not hold in that facility is 403 and does not burn the refresh token; `role` without `facility_id` is 422.
  If the stored role is gone at refresh time the facility default applies.
- `GET /me` lists **both memberships** (same `facility_id`, roles `admin` and `doctor`) and adds `active_facility_id` and `active_role` of the
  calling token. `GET /team` returns **one row per person** with `role` (primary, `admin` first) and `roles` (all of them).
- Only this pair is allowed. Migration 000145 drops the old one-role-per-facility unique index and adds a trigger: a second membership of the
  same user in a facility is accepted only in a `solo_doctor` facility and only as `admin` + `doctor`; anything else raises
  `unique_violation` (the team code already maps that to "already a member").
- Existing solo owners (`facilities.created_by` with an `admin` membership) are backfilled with the `doctor` membership. The down migration removes
  it and restores the unique index.
- Dashboard (#168): "the solo owner counts as a doctor" now asks the membership (`IsDoctor`) instead of the facility kind.

## Dedup rules (where two rows for one person would otherwise leak)
- Team list: grouped by user. Last-admin check: counts admin rows; removing a member deletes all their rows in the facility.
- Audit feed: one role per sign-in event (the non-admin role first), actor looked up once per facility.
- Controlled-drug witness role: a non-admin role wins.
- Permit overview (compliance): a solo owner is checked as the doctor they are.
- Login auto-selects the facility when the user belongs to exactly one *facility* (two roles there still count as one).

## Consequences
- A solo doctor flips between two roles by calling switch-facility; clients should offer a role switch for a facility where `GET /me` lists two roles.
  Acting as `admin` the clinical endpoints answer 403 (including `/me/signing-pin`); acting as `doctor` team, settings and billing do.
- No per-module role refactor and no new token claim: the 275 comparisons stay. A future move to "a principal with several roles" can still
  replace this; the data model (one row per role) already supports it.
- Tenant isolation is unchanged: facility and role always come from the token, and a role is only issued if a membership row exists.
