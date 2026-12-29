# Security and compliance

> This is an engineering checklist, not legal advice. Have a lawyer confirm obligations before handling real patient data.

## Context
Medikmu stores medical records, which are **specific personal data** under Indonesia's Personal Data Protection Law (UU PDP, UU 27/2022).
Electronic medical records (Rekam Medis Elektronik) are also regulated by the Ministry of Health (Permenkes 24/2022), and facilities
may need to integrate with **SatuSehat**. The web app already models these areas under `features/compliance`.

## Engineering baseline

### Implemented (each is covered by a test unless noted)
- Passwords hashed with argon2id; login does not reveal whether an email exists (same error, equalized timing).
- Short-lived access JWTs (HS256; algorithm, issuer and expiry enforced; `alg=none` rejected) and rotating opaque refresh
  tokens stored only as SHA-256 hashes. Reusing an already-used refresh token revokes the whole session.
- Authorization (role + facility, or account ownership) enforced in the service layer; tenant isolation tested at the service,
  HTTP and Postgres levels. Another tenant's data is a 404, never a 403.
- Audit log for patient reads and writes and for facility/team/invite changes (`audit_logs`); reads of patient data are
  fail-closed. Audit entries contain IDs only, never names, emails, search text or tokens. Push payloads (FCM) carry a static title, the kind and a notification id only; no names, diagnoses or values. Device tokens are never logged. Admins read the feed at `GET /audit-logs` (names are resolved at read time); client-originated events accept only allowlisted actions and metadata keys.
- Invite tokens: 256-bit, one-time, stored hashed, 7-day expiry, bound to the invited email, atomic single use, and every
  failure looks the same.
- Rate limiting of login, register and refresh per client IP (in-memory; see limitations).
- Exact-origin CORS; request bodies capped at 1 MiB; unknown JSON fields rejected (no mass assignment); parameterized SQL only.
- Responses with personal data or tokens are `Cache-Control: no-store`; NIK is masked in lists.
- The public placeholder `JWT_SECRET` is refused outside plain local development; `make .env` generates a random one (not covered by a Go test).
- Postgres and Redis ports bind to `127.0.0.1` in the dev stack (verified by reading `docker-compose.yml`, not by a test).
- Per-account login throttling (Postgres `login_throttle`, keyed by `sha256(lower(email))`): from the 5th consecutive failure the account
  is locked with exponential backoff (1 min doubling to 15 min), identically for unknown e-mails; success resets it. Changing the password
  with a wrong current password counts too. Tested at service, handler and store level.
- Password reset by e-mailed 6-digit code (HMAC-hashed at rest, 10 minutes, single use, burned after 5 wrong tries, a new code invalidates
  the old one) followed by a single-use 10-minute reset token. `forgot-password` answers identically for unknown e-mails and its hourly cap
  (5 per e-mail) applies equally to both. Reset and change-password revoke sessions (change-password keeps the caller's own session, via the
  `sid` claim in the access token; access tokens already issued live up to 15 minutes). Password policy: 12-128 characters, not the e-mail local part.
- Auth events (`auth_events`: sign in, failed sign in, password change/reset, e-mail change) store IP and user agent, and only a hash of the
  e-mail for unknown users. E-mail bodies, codes and tokens are never logged; the dev `log` mailer prints bodies only when `APP_ENV=development`
  and production refuses `MAIL_DRIVER=log`.
- Files: signed URLs valid 5 minutes, no public bucket, random object keys, per-purpose type/size limits enforced on declare and re-checked
  (size, type, magic bytes) on complete, upload bound to a SHA-256 and content type, other users' files answer 404, medical downloads are
  audited (IDs only) and fail closed, file names and URLs are not logged, abandoned uploads are swept hourly. See ADR 0006.
- Doctors' tax IDs (NPWP/NIK, accounting #48): stored per person in `user_tax_ids`, sealed with AES-256-GCM under `TAX_ENC_KEY` (the user
  id is additional data, so a copied ciphertext opens for nobody else); never stored or logged in clear, never returned in full except to the
  admin (audited, IDs and counts only), masked to the last four digits for finance. Without the key the endpoints answer 503. Losing the key
  makes the stored values unreadable: back it up. Tested at service level (sealing, user binding, masking, audit) and against Postgres.
- MyTax (accounting #49) is the documented exception to the facility-scoping rule: a practitioner's own tax-return worksheet is personal
  data, so `mytax_returns` is keyed by `(user_id, year)` with no `facility_id` and no query can reach it through a facility. The module never
  takes a user id from a request (every call acts on the caller), so admins, colleagues, finance and platform staff have no access path.
  The worksheet is sealed with AES-256-GCM under `TAX_ENC_KEY` (user and year as additional data), exports are `no-store`, audit rows carry
  the year and format only, and nothing about amounts, tax ID or bank text is logged. Tested with two doctors of the same facility and
  against Postgres.

### Planned (not done yet; do not assume they exist)
- **Malware scanning of uploads** (the `quarantined` status is only a hook) and image resizing/dimension checks.
- **HTTPS and HSTS.** Production Caddy terminates TLS but HSTS is not configured; ngrok terminates TLS in development.
- **Per-IP rate limiting is in memory** (one process). Per-account throttling is in Postgres and survives restarts; move the per-IP limiter to Redis before running several instances.
- **Tamper-resistant audit log**: append-only is enforced by a database trigger; retention rules are still to be decided.
- **Encryption at rest** (disk encryption, encrypted backups) and **tested restores** (`deploy/backup.sh` is written but never run against a real backup target).
- **Dependency and image scanning in CI** (`govulncheck`, Dependabot): CI currently runs vet, tests, lint, OpenAPI lint and a Docker build only.
- Secret rotation process; error tracking that scrubs PII.

## Known limitations (accepted for now)
- **Removed staff keep access for up to 15 minutes.** Access tokens are stateless JWTs: removing someone from a
  facility stops them from refreshing (the membership is re-checked, covered by a test), but a token already issued
  works until it expires (`ACCESS_TOKEN_TTL`, default 15m). If that window is too long for a customer, shorten the TTL
  or add a per-request membership check (one indexed query) or a token deny-list in Redis.
- **A revoked session keeps its access token for up to 15 minutes** (same stateless-JWT limit as above). Revoking stops refreshing at once.
- **Signing PIN** is an argon2id hash, never an authentication factor. Attempts are counted in Postgres before the PIN is checked (5 wrong in 15
  minutes lock signing for 15 minutes), so parallel guessing cannot beat the limit. Signing tokens are stored hashed, single use, 120 seconds.
- **Two-step verification (TOTP).** Authenticator secrets are encrypted with AES-256-GCM (key `TOTP_ENC_KEY`, required in production, bound to the
  user id) and never returned after setup. Backup codes and challenge / device tokens are stored hashed. Wrong second-factor codes share the login
  throttle. **Losing or changing `TOTP_ENC_KEY` makes every enrolled secret unreadable**; there is no key rotation yet, and recovering a locked-out
  user is a manual operation (delete their `user_totp` row after verifying their identity), never an API that bypasses 2FA.
- **Phone OTP and sign-up by phone.** Codes are 6 digits, HMAC-hashed with a key derived from the JWT secret, valid 5 minutes, one active code per phone and
  purpose, 5 wrong tries burn the code. Counters are kept in Postgres (`otp_codes`, no Redis): 60 s between codes and 5 per hour per phone and purpose,
  20 per hour per IP (the IP is stored with each code row and swept with it). Unknown phones get a stored (never sent) code, so answers, limits and timing
  do not reveal registered numbers; a reset code is sent only to a verified phone. OTP sign-in never skips two-step verification (it returns the challenge).
  The registration token is single use, valid 15 minutes, stored hashed. Phone-only accounts have no e-mail and no password hash; consent to the terms and
  privacy policy is recorded in `users.consent_at`. **There is no SMS provider yet:** only development prints codes (APP_ENV=development); other environments
  answer 503 `sms_unavailable`. Choosing one needs a data-processing review (the number and the code transit the provider) before it is wired in.
- **Remembered devices** (`device_token`, 30 days) skip only the second step, not the password. They are removed when 2FA is turned off.
- **Sign-in activity** (`auth_events`) is deleted after 12 months by an hourly sweeper; sessions have no GeoIP location.
- **Licence numbers and integrations** (settings module). Licence numbers (STR, SIP, STRA, SIPA) are identifiers, not secrets, but audit rows and
  logs carry ids only, never the numbers. Connecting an app only flips a flag and is audited; storing real SATUSEHAT or BPJS P-Care credentials needs
  a security review first (encrypted at rest, like the two-step secrets). Nothing verifies a licence yet, so `licence_verified` is always `false`.
- **Compliance permits** (#50) are the same licence numbers as above: `PUT /compliance/permits/{userId}` is admin-only, limited to members of the caller's facility, audited with ids only (`compliance.permit.save`), and clears that person's licence verification when a number changes. The clinic's papers may carry a scanned `permit_document` (facility-owned file, not medical).
- **Patient consents** (#51) are legal evidence and medical-adjacent data: rows are immutable in the database (trigger), withdrawal is a one-time addition, there is no delete (retention follows the medical-record rules), and every read and write is audited with ids only (`consent.create|read|check|withdraw`; the register filter logs `has_query`, never the patient-name text). Clinical consent is separate from the UU PDP consent to data processing.
- **Incident reports, hand hygiene and waste logs** (#52). Incident descriptions are free text and may hold medical information: they are never logged and never written to the audit log (ids, type and grade only). Patient identity on an incident (id and, in the CSV, name) is limited to admin and doctor, as is the incident CSV export (audited as `incident.export`). Records are append-only by database trigger; there is no edit or delete endpoint.
- **Compliance reports** (#53). The SATUSEHAT FHIR bundle carries NIK and diagnoses, so it is admin-only, `no-store`, capped and audited with the range and counts (never names or NIK). The readiness list shows patient names but never a NIK and is audited. The NIK column of `patients` is stored as plain text today; encrypting it at rest (and blind-indexing the uniqueness check) is a follow-up before real data.
- **SATUSEHAT connector.** Each facility's client secret is sealed with AES-GCM (key `SATUSEHAT_ENC_KEY`, facility id as associated data) and cannot be read back through the API; losing the key makes stored secrets unreadable, so back it up. Only the admin of the facility can save, test, retry or sync. Sending is automatic once enabled, so it is limited to visits finished after the switch was turned on and to patients with a 16-digit NIK. Every send writes `satusehat.send` (appointment and patient ids, diagnosis count) before the data leaves, and a failed audit write stops the send. The bundle carries the IHS number, the organisation and ICD-10 codes only: no names, NIK or free text. The identity verification code SATUSEHAT issues is kept sealed, bound to facility and patient; its response (code and token URL) is `no-store` and never logged, and starting a verification is audited by patient id only. A doctor's NIK (needed to find them as a Practitioner) is sealed the same way, with the facility and the doctor as associated data, is never returned by the API and is audited by doctor id only. Outbox rows keep a short error code, never the platform's message, and nothing about a patient is logged. Using the sandbox with real patients' data is not allowed: the dev API is public through ngrok, so use fake data and the sandbox's test NIKs.
- **Rate limiting is in-memory and per process** (`httpx.Limiter`). Fine for one instance; use Redis before running several.
- **Audit log is append-only in the database** (trigger rejects UPDATE and DELETE; migration 000009). A superuser or a schema migration can still bypass it, and there is no purge, so retention is unbounded until a policy is set. Streaming the log to write-once storage is still open.
- **Development runs through a public ngrok URL** ([ADR 0004](adr/0004-dev-via-ngrok.md)): fake data only.
- **Admin actions are audited after the change is made**, not in the same transaction. If auditing fails the request
  returns an error although the change was applied. Reads of patient data are fail-closed (no audit, no data).

## Staff-initiated chat (privacy rule)
A doctor may open a chat with a patient (`POST /conversations` with `patient_id`), but never cold. All of these hold, checked in the chat
service and not only in the handler:
- the caller is a **doctor** with a directory profile at the facility (nurse, admin and other roles cannot: they could not read the chat afterwards);
- the patient record belongs to the **caller's facility** and is **linked to a patient-app account**, so the family chose to connect it (no link:
  422 `no_patient_account`; the same answer for a record of another facility, so existence is not revealed);
- the patient has a **booking or visit at that facility that is not cancelled**, starting within the **last 90 days or in the future** (otherwise 403
  `no_recent_booking`). A booking made in the app that is not checked in yet counts through its family member.
The conversation is the same object the parent sees in the app. It is idempotent (one per doctor and family member), the patient gets a chat
notification with ids only when it is created, and every success writes a `conversation.start` audit row with the patient record id and the
conversation id (no text, no names). The patient-side rule (a booking with that doctor, a member the caller owns) is unchanged.

## Immunization reports and exports
The immunization register, KIPI export and coverage report are for doctor and admin. They export the dose severity, never the free-text reaction
note; the KIPI export and the coverage report are audited (`immunization.export.kipi`, `immunization.report.coverage`) with dates and counts. The
immunization FHIR bundle (`GET /compliance/satusehat/fhir-immunizations`) carries the NIK like the visit bundle, so it is admin-only, `no-store`,
capped (93 days, 5,000 doses), skips patients without a NIK and is audited as `satusehat.export.immunizations` with counts. All CSV cells go through
`internal/platform/csvsafe` (formula characters get an apostrophe prefix).

## Privacy features to plan for
- Patient consent records (`consent`), with purpose and timestamp.
- Patient right of access and export of their own data.
- Data retention and deletion policy (medical records have mandatory retention periods; deletion is not simply `DELETE`).
- Incident response: who is told, how fast (the PDP Law has breach-notification duties).

## Before launch
- [ ] Legal review of data residency, consent text and terms
- [ ] Penetration test or at least an OWASP ASVS L1 review
- [ ] Restore drill from backup
- [ ] Privacy policy and data-processing agreements with facilities
