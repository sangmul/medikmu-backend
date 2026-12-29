# Client guide (mobile and web)

How to talk to the Medikmu API. The contract is `api/openapi.yaml` (interactive: `/docs` outside production).
Everything below describes behavior that is implemented and tested.

## Base URL and headers
- Base: `https://<name>.ngrok-free.app/api/v1` during development ([dev-ngrok.md](dev-ngrok.md)).
- JSON in, JSON out: `Content-Type: application/json`. Unknown request fields are rejected with 400 (no silent ignoring).
- Authenticated calls: `Authorization: Bearer <access_token>`.
- **Web only:** send `ngrok-skip-browser-warning: 1` on every request, or ngrok's free tier answers with an HTML page.
  The origin of the web app must be listed in the API's `CORS_ALLOWED_ORIGINS`. A browser may send `X-Device-Name` and `X-Platform` on sign-in and may read `Content-Disposition` (download file name), `Retry-After`, `Location` and `X-Skipped-Patients`. Mobile apps need neither.
- Development data only: the dev URL is public. Never type real patient data into it.

## Authentication
Tokens: **access** (JWT, 15 minutes) and **refresh** (opaque, 30 days). Both come from `register`, `login`, `refresh`
and `switch-facility`.

| Call | Notes |
|---|---|
| `POST /auth/register` | Creates a patient account and signs in. 409 `email_taken` / `phone_taken`. |
| `POST /auth/login` | Wrong password and unknown email give the same 401 `invalid_credentials`. |
| `POST /auth/refresh` | Returns a **new pair**. The old refresh token stops working immediately. |
| `POST /auth/logout` | Revokes the whole session. Idempotent. |
| `POST /auth/switch-facility` | Moves the session into a facility you belong to (see below). |
| `POST /auth/otp/request`, `/auth/otp/verify`, `/auth/register-phone` | Phone sign-in and sign-up (see "Phone sign-in" below). |
| `POST /auth/bpjs` | Reserved: always 501 `not_implemented`. |

### Refresh without logging users out (read this)
Refresh tokens rotate. If a refresh token that was **already used** is presented again, the server assumes it was
stolen and **revokes the entire session**. So a client that fires two refreshes at once (two requests both getting 401
at the same moment) will sign the user out.

- Keep **one** refresh in flight. Queue the other requests behind it, then retry them with the new access token.
- Always **save the new refresh token** before using the new access token. Losing it means logging in again.
- Refresh a little early (for example at 80% of `expires_in`) instead of waiting for a 401.
- Store refresh tokens in secure storage (Keychain/Keystore on mobile). Not in `localStorage` if you can avoid it.

### Which facility am I in?
A user is a patient by default and can also be staff of facilities. An access token carries at most one active
facility; staff endpoints (`/patients`, `/team`, ...) need it, patient endpoints (`/family-members`, `/me/profile`) do not.

- `login`: if the user belongs to **exactly one** facility it becomes active. Otherwise there is none: call
  `GET /me` (it lists `memberships`) and then `POST /auth/switch-facility` with the chosen `facility_id`.
- `switch-facility` needs **both** the access token (`Authorization: Bearer`) and the `refresh_token` in the body; with either missing it
  answers 401 `unauthorized` or `invalid_token`. Body: `{"refresh_token": "...", "facility_id": "<uuid>"}`; an empty `facility_id` returns to the personal
  (patient) context. It rotates the refresh token like `refresh` does. A rejected switch (403) does **not** consume it.
- **Solo practice owner (ADR 0010):** the creator of a `solo_doctor` facility holds two memberships there, `admin` and `doctor` (`GET /me` lists both with
  the same `facility_id`; `active_facility_id` and `active_role` show what the current token acts as). Pass `"role": "doctor"` (or `"admin"`) to
  `switch-facility` to choose; omitted means `admin`. The choice survives `refresh`. Acting as `doctor` the owner prescribes, signs, sets the signing PIN, is in
  `GET /doctors` and the doctor dashboard; acting as `admin` they manage team, settings and billing. A facility picker should group memberships by `facility_id`.
- A staff endpoint called without an active facility returns 403.

## Onboarding flows
**A doctor or clinic starts (web):**
1. `POST /auth/register`
2. `POST /facilities` `{name, kind: solo_doctor|clinic|hospital|pharmacy, ...}`: you become its admin (max 5 per account). Clinics send `clinic_class` (`bersama|pratama|utama`; non-bersama also `operating_permit_number`; `specialties` for utama), pharmacies `sia_number`, hospitals `facility_code`/`hospital_class`/`beds`/`departments`/`admin_contact`. Upload permit files first (`purpose: permit_document`) and pass `documents: [{kind, file_id}]`. New facilities are `verification_status: pending` (set by platform staff, no endpoint here).
3. `POST /auth/switch-facility` with the new facility `id`.
4. `POST /invites` `{email, role}`: the invite is e-mailed (link `{WEB_BASE_URL}/join?token=...`; `email_sent` tells whether it was accepted for delivery) and the response also contains the one-time `token`. `POST /invites/{id}/resend` rotates the token and re-sends (3 per day).

**Staff joins:**
1. The invitee registers (or logs in) with **the invited email address**.
2. `POST /invites/accept` `{token, credentials}` (doctor: `str_number` 16 digits, optional; pharmacist: `stra_number` at least 10, **required**; checked before the invite is used, 422 otherwise). Every failure is the same 400 `invite_invalid` (wrong email, used, revoked, expired).
3. `POST /auth/switch-facility` with the returned `facility_id`.

**Removed staff:** their existing access token keeps working until it expires (at most 15 minutes) but cannot be refreshed.

## Facility profile and settings
- `GET/PUT /facilities/current`: PUT is the full editable profile (admin only). `kind` and `clinic_class` cannot change: 422 `immutable_field`.
  Logo: upload with `purpose: facility_logo`, send `logo_file_id` (null removes it); the response has a short-lived `logo_url`.
- `GET/PUT /facilities/current/settings` (read: any staff, write: admin). `pharmacy_billing: combined` only for clinics that are not `bersama`
  (422 `not_applicable`); at least one `accepted_payments` method must stay on (422 `no_payment_method`).
- `GET /me` memberships now carry `facility_name`, `facility_kind`, `clinic_class`, `verification_status`, `joined_at`.
- A file id that is not your ready upload of the right purpose is 404 `file_not_found`.

## Audit log (admin only)
- `GET /audit-logs` filters: `from`, `to` (Asia/Jakarta days, `to` inclusive, max 366 days), `actor_id`, `role`, `action` (exact, or a prefix when it ends with `.`),
  `patient_id`, `resource_type`, `q` (action code and actor name only), `limit`, `cursor`. Newest first; sign-ins of current staff are included
  (`auth.sign_in`, `auth.sign_in_failed`). A removed member's name is `Mantan anggota`. Other roles get 403.
- `GET /audit-logs/export` returns CSV (UTF-8 with BOM) for the same filters; more than 100,000 rows is 422 `range_too_large`; the export is audited.
- `POST /audit-logs/events` (any staff role) records browser-only actions: `report.export`, `document.print`, `receipt.print`, `record.print`,
  `bill.receipt.print`, `audit.export`. Only the metadata keys listed in the spec are accepted (scalars, no spaces in text). Actor, role, facility and IP come from the token.

## Notifications, preferences and devices
One set of endpoints for both apps; the **shape follows the token context** (facility context = web staff, personal context = patient app).
- `GET /notifications?unread=&category=&limit=&cursor=`: staff get `{kind, title, detail, link{path,resource_type,resource_id}, read}`, patients get
  `{category, title, body, family_member_id, target{type,id}, read_at}`. Both return `unread_count`. Text is rendered when you read it (names are
  never stored in the notification). Entries older than 90 days disappear. A user removed from a facility stops seeing its notifications at once.
- `POST /notifications/read` with `{"ids":[...]}` or `{"all":true}` (not both) returns `{updated, unread_count}`; repeating it is harmless.
- `GET|PUT /me/notification-preferences`: staff = four toggles (`appointment_requests`, `abnormal_labs`, `messages`, `daily_summary`); patients =
  `channels`, `categories`, `quiet_hours` (device timezone). PUT is a full replace. `categories.system.push` cannot be false (422 `category_required`).
  Security alerts are always on. `sms` and `daily_summary` are stored but nothing is sent yet.
- `POST /devices` `{platform, token|fcm_token, device_id?, device_name?, timezone?...}` (201 new, 200 refreshed); a token that shows up under another
  account moves to the caller. `DELETE /devices/{id}` takes the registration id or your `device_id`, is always 204, and is called on sign-out.
- Push payloads carry only a generic title and `kind` + `notification_id`; fetch the details with `GET /notifications`.
- `GET /me/home?family_member_id=` (patient context): 404 `family_member_not_found` for someone else's member. Visits, attention cards and lab counts
  are empty/zero until those modules exist; `has_unread_notifications` is real.
- Errors on these endpoints use `validation_failed` (422) like the rest of the API.

## Security settings (staff web)
- `GET /me/sessions`: one row per signed-in device (`device_name`, `platform`, `ip`, `last_active_at`, `current`). `approx_location` is always `null`
  (no GeoIP). Send `X-Device-Name` and `X-Platform` (`web|android|ios`) on login to name the device; otherwise they come from the User-Agent.
- `DELETE /me/sessions/{id}` signs one device out (404 `session_not_found`, also for someone else's id); `POST /me/sessions/revoke-others {}` returns
  `{revoked}`. **A revoked device cannot refresh, but its access token works until it expires (15 minutes at most).**
- `GET /me/security/activity?limit=&cursor=` (default 10, max 50): your own sign-ins, failures and credential changes, newest first, kept 12 months.
  `latest_failed_alert` is the newest failure of the last 7 days while `failed_signin_alert` is on.
- `GET|PUT /me/security`: `auto_lock_minutes` (0, 5, 15, 30), `pin_on_lab_review`, `failed_signin_alert`, `sms_backup`. PUT needs all four.
  The server only stores auto-lock; the web UI enforces it. `sms_backup: true` needs a verified phone (422 `phone_not_verified`).
- `PUT /me/signing-pin {new_pin, current_password}` (doctor, nurse, pharmacist): 6 digits, no all-same, runs or repeated blocks (422 `invalid_pin`).
- `POST /me/signing-pin/verify {pin}` returns `{signing_token, expires_in: 120}`. Sign endpoints of other modules take that token (single use) or
  `signing_pin`. 5 wrong PINs in 15 minutes: 423 `signing_locked` with `details.retry_after_seconds` and `Retry-After`. 409 `signing_pin_not_set`.

## Two-step verification (staff web, opt-in)
- Enrol: `POST /me/security/2fa/setup {password}` returns `secret`, `otpauth_uri` (render it as a QR code) and `expires_in: 600`; then
  `POST /me/security/2fa/enable {code}` returns `backup_codes` (10, `XXXX-XXXX`) **once**. The other sessions are signed out.
  The secret is never returned again. `GET /me/security/2fa` returns the status (`enabled`, `enabled_at`, `backup_codes_remaining`, `method`).
- `POST /me/security/2fa/backup-codes {password}` replaces the codes; `DELETE /me/security/2fa {password, code}` turns it off (the code may be a
  backup code). Errors: 409 `two_step_already_enabled | two_step_setup_missing | two_step_not_enabled`, 400 `otp_invalid`, 403 `invalid_credentials`.
- **Sign-in changes only for users who enabled it.** `POST /auth/login` then returns 200 with
  `{two_factor_required: true, challenge_token, expires_in: 300, methods}` instead of tokens. Finish with
  `POST /auth/login/2fa {challenge_token, code, remember_device?}`: the same `TokenPair`, plus `device_token` when `remember_device` is true.
  Store the `device_token` and send it as `device_token` in later `POST /auth/login` bodies to skip the second step for 30 days.
  `code` is a 6-digit authenticator code (each 30 s step works once) or a backup code (once). 400 `challenge_expired` means start over with login.
  Wrong codes count toward the same lock as wrong passwords (429 `too_many_attempts`).
- A client that ignores `two_factor_required` would treat the response as a failed login: check for it before reading `access_token`.

## Settings: practitioner profile, call settings, connected apps
- `GET|PUT /me/practitioner` (doctor, nurse, pharmacist, admin; 403 `forbidden` for others). PUT needs `specialty` (free text; the server does not
  enforce the shared specialty list yet), takes `title`, `bio` (max 500) and a partial `credentials` object: an omitted key is kept, `null` or `""`
  clears it. `photo_file_id`: omit = keep, `null` = remove, otherwise a ready `practitioner_photo` upload of yours (404 `file_not_found`). Upload it
  with `POST /files` first. `photo_url` is a short-lived signed URL: do not store it. `str_number` is 16 digits, `stra_number` 10+ digits, expiries
  `YYYY-MM-DD` up to 15 years ahead. Changing a licence **number** resets `licence_verified` and notifies the facility admins (no endpoint verifies a
  licence yet, so it stays `false`). SIP and SIPA are stored per person, not per facility, in this version.
- `GET|PUT|DELETE /me/call-settings` (doctor, nurse, admin, staff), per user and per facility. `DELETE` resets and returns the defaults. Only
  `{nama}`, `{dokter}`, `{ruang}` are allowed in `speech` and `screen` (422 `unknown_placeholder`); `repeat` 1-5 (integer), `rate` 0.5-1.5.
- `GET /integrations` (any staff role) returns the catalogue with `connected`, `connected_at`, `status` (`active|available`) and `launched`.
  `PUT /integrations/{key} {"connected": bool}`: facility-scope apps need the admin, `google_calendar` (scope `user`) is the caller's own. 409
  `integration_unavailable` when connecting an app with `launched: false`. For now this only flips a flag (and is audited); no OAuth or credentials.
- Unknown JSON fields are rejected with 400 `invalid_request`; validation failures are 422 `validation_failed` (or the code named above).

## Errors
Always this shape; branch on `code`, show `message` (Indonesian) to users:
```json
{ "error": { "code": "validation_failed", "message": "Data tidak valid.", "details": { "phone": "nomor telepon harus 9-15 digit" } } }
```
`details` (field name → reason) is present on 422.

| Status | Meaning | Typical codes |
|---|---|---|
| 400 | malformed JSON or unknown field, bad codes | `invalid_request`, `invite_invalid`, `otp_invalid`, `otp_expired`, `reset_token_invalid` |
| 401 | missing/invalid/expired token or bad credentials | `unauthorized`, `invalid_token`, `invalid_credentials` |
| 403 | signed in but not allowed (wrong role, or no active facility) | `forbidden` |
| 404 | not found, **or belongs to someone else** (never reveals which) | `not_found`, `patient_not_found` |
| 409 | conflict | `email_taken`, `phone_taken`, `nik_taken`, `already_member`, `invite_pending`, `last_admin`, `facility_limit`, `family_limit` |
| 422 | validation failed (see `details`) | `validation_failed` |
| 429 | too many requests: wait `Retry-After` seconds | `rate_limited`, `too_many_requests`, `too_many_attempts` (login; `details.retry_after_seconds`), `otp_attempts_exceeded` |
| 500 | server error | `internal_error` |

On 401 with a valid session: refresh once, then retry the request once.

## Rate limits
`/auth/login`, `/auth/register` and `/auth/refresh` allow about 20 requests per minute per client IP (bursts of 10).
Honor `Retry-After`. Do not retry in a tight loop.

## Pagination
List endpoints that can grow (`GET /patients`) use cursors: `?limit=20&cursor=<opaque>` → `{ "data": [...], "next_cursor": "..." | null }`.
Pass `next_cursor` back unchanged; stop when it is `null`. `limit` is 1–100 (default 20). Small per-account lists
(`/family-members`, `/team`, `/invites`) return everything under `data`.

## Data handling
- Dates are `YYYY-MM-DD`; timestamps are RFC 3339 in UTC. Format for Asia/Jakarta on the client.
- IDs are UUIDs. Treat them as opaque strings.
- **NIK** (national ID): 16 digits; spaces and dashes are ignored. Patient lists return `nik_masked` (`3174 **** **** 8901`) and
  only the detail view returns the full number. Do not log or cache it. Responses carrying personal data are `Cache-Control: no-store`.
- Phone numbers of accounts and patients are validated (9-15 digits) and normalized to digits, keeping a leading `+`, so
  `0812-3456-7890` and `081234567890` are the same number (a duplicate gives 409 `phone_taken`). A facility's phone is stored as typed.
- Patient records are created with `"consent": true`; the server rejects the request otherwise.
- Searching patients (`?q=`) matches name, MRN prefix and phone digits.

## Not built yet (do not depend on it)
 an SMS provider outside development, passkeys and BPJS sign-in, video consultations (the `video` visit type books a slot, the session is post-MVP),
and BPJS card activity status. See [endpoints-roadmap.md](endpoints-roadmap.md).

## Phone sign-in (patient app)
SMS codes need a provider, and none is chosen yet. **Only development has the console fake** (`APP_ENV=development` prints the code to the API
log); everywhere else `otp/request` answers 503 `sms_unavailable`, so keep e-mail sign-in as the fallback.
1. `POST /auth/otp/request {phone, purpose:"sign_in"}` (always 202, same answer for a registered or unknown number) returns `{sent, otp_id, expires_in: 300,
   resend_after: 60, channel:"sms"}`. Any spelling works (`0812...`, `62812...`, `+62812...`). Limits: 60 s per phone, 5/hour per phone, 20/hour per IP
   (429 `rate_limited`, wait `Retry-After`).
2. `POST /auth/otp/verify {otp_id, code}`:
   - registered phone: tokens with `is_new_account:false` (or the 2FA challenge, if the account has two-step verification: finish with `/auth/login/2fa`);
   - unknown phone: `{is_new_account:true, registration_token, expires_in: 900, phone}`, then `POST /auth/register-phone {registration_token, full_name,
     consent:true, email?}` (201, tokens). The account has no password (`GET /me` shows `has_password:false`, `email:null`); the user can set one with
     `POST /auth/change-password {new_password}` (no `current_password` needed while there is none).
   - wrong, expired or used code: 400 `otp_invalid`; 5 wrong tries: 429 `otp_attempts_exceeded` (request a new code).
3. Forgot password by phone: `POST /auth/forgot-password {phone}` (or `otp/request` with `purpose:"reset_password"`), then `otp/verify` returns a
   `reset_token` for `POST /auth/reset-password`. Only an account whose phone is **verified** gets a code.
4. Verify the profile phone: `POST /me/phone/verify` (bearer; 409 `phone_missing` / `phone_already_verified`), then `otp/verify` **with the bearer token**
   returns `{phone_verified:true}`. Changing the phone in `PUT /me/profile` resets the verification.
5. A number typed into a profile but never verified does not block sign-up: whoever verifies it by SMS owns it and the unverified claim is cleared.

`PUT /me/profile` also takes `avatar_file_id` (omit keeps, `null` removes, otherwise an uploaded `avatar` file of yours; 404 `file_not_found`) and
`locale` (`id` or `en`). `GET /me` returns `avatar_url` (a short-lived signed URL: do not store it), `locale`, `has_password` and `created_at`.
Family members show `bpjs.active` and `bpjs.checked_at` (null until BPJS is integrated), `avatar_file_id`/`avatar_url` (null) and `patient_links_count` (0).

## Account recovery (e-mail)
- Forgot password: `POST /auth/forgot-password {email}` (always 202) -> `POST /auth/verify-otp {purpose:"password_reset", email, code}` returns a
  `reset_token` -> `POST /auth/reset-password {reset_token, new_password}` (204; all sessions are revoked, sign in again).
- Signed in: `POST /auth/change-password` (other sessions are revoked, this one stays), `POST /auth/email-verification/send` then
  `POST /auth/verify-otp {purpose:"email_verification", code}`, `POST /me/email/change-request` then `verify-otp {purpose:"email_change", code}`.
- `GET /me` returns `email_verified`. An unverified e-mail does not block sign-in.
- In development `MAIL_DRIVER=log` prints the mail (including the code) to the API log.
- Password length: `register`, `change-password` and `reset-password` all require 12-128 characters (422 `validation_failed` with `details.password` on register,
  `weak_password` with `details.new_password` on change and reset). Forms should ask for 12 on every path.

## Files
1. `POST /files` `{purpose, file_name, content_type, size_bytes, sha256}` returns `upload {method, url, headers}`.
2. `PUT` the bytes to `upload.url` with **exactly** `upload.headers` (including `x-amz-checksum-sha256`) before it expires (5 minutes).
3. `POST /files/{id}/complete` makes it `ready`. Then reference the id from other resources (`POST /facilities` takes `file_ids`).
4. `GET /files/{id}` returns a 5-minute `download.url`. Another user's file is 404, never 403.
In development the URLs point at this API (`PUBLIC_BASE_URL`); behind ngrok set it to the https URL.
