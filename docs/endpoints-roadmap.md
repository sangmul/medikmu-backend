# Endpoint roadmap

All under `/api/v1`. Status: ☐ todo, ☑ in `api/openapi.yaml`. Derived from `medikmu-web` and `medikmu_mobile`.

## Phase 1 — Foundation
- ☑ `POST /auth/register`, `/auth/login`, `/auth/refresh`, `/auth/logout`, `/auth/switch-facility`, `GET /me` (implemented: `internal/auth`)
- ☑ Account recovery (e-mail): `POST /auth/forgot-password`, `/auth/verify-otp`, `/auth/reset-password`, `/auth/change-password`, `/auth/email-verification/send`, `POST /me/email/change-request`, per-account login throttling (Postgres), `POST /invites/{id}/resend` and e-mailed invites (`internal/platform/mailer`)
- ☑ Phone auth (`internal/auth`): `POST /auth/otp/request`, `/auth/otp/verify`, `/auth/register-phone`, phone forgot-password, `POST /me/phone/verify`, per-phone and per-IP OTP limits in Postgres; `POST /auth/bpjs` reserved (501)
- ☐ A real SMS/WhatsApp provider (`internal/platform/sms` has only the development console sender, so production answers 503 `sms_unavailable`), passkeys, per-IP limiter on Redis for the other endpoints
- ☑ Files (implemented: `internal/files`, ADR 0006): `POST /files`, `POST /files/{id}/complete`, `GET|DELETE /files/{id}`
- ☐ `POST /devices` (FCM token), `GET /notifications`
- ☑ Facilities and team (implemented: `internal/facilities`): `POST /facilities`, `GET|PUT /facilities/current`, `GET /team`, `DELETE /team/{userId}`, `GET|POST /invites`, `DELETE /invites/{id}`, `POST /invites/accept`
- ☑ Facility profile (clinic class, pharmacy/hospital fields, documents, logo), `GET|PUT /facilities/current/settings`, invite-accept credentials, richer `GET /me` memberships
- ☑ Audit log: `GET /audit-logs`, `GET /audit-logs/export`, `POST /audit-logs/events` (`internal/auditlog`); append-only enforced in the database
- ☑ Notifications (`internal/notifications`): in-app list, mark read, preferences (staff and patient), devices, `/me/home` shell, FCM push (no-op without credentials), `Notify` for producer modules
- ☑ Security settings (`internal/auth`): sessions list and revoke, sign-in activity, security preferences, signing PIN with lockout and single-use signing tokens
- ☑ Two-step verification (`internal/auth`): TOTP enrolment, backup codes, login challenge, remembered devices (SMS fallback not built)
- ☑ Settings (`internal/settings`): practitioner profile and licences, call settings, connected-apps catalogue and flags (real OAuth/credential handshakes, per-facility SIP, licence verification endpoint still open)
- ☐ Notifications later: daily-summary e-mail (needs the schedule module), SMS, real `/me/home` sources, patient names in staff details, WebSocket
- ☐ Team later: change a member's role, leave a facility

## Phase 2 — Core care
- ☑ Patients (implemented: `internal/patients`): `GET|POST /patients`, `GET|PUT|DELETE /patients/{id}` (DELETE archives, admin only)
- ☐ Patients later: link to a patient app account (`patients.user_id`), duplicate-person warning (name + birth date), merge, import
- ☐ **Doctors, appointments and booking: design ready, needs decisions: [design/appointments.md](design/appointments.md)**
- ☑ Doctors directory and profile (implemented: `internal/doctors`): `GET /doctors`, `GET|PUT /doctors/{userId}/profile`; `facilities.timezone` on `GET|PUT /facilities/current`. The `bookable` needs-an-hours-row rule is enforced (wired in `cmd/api/main.go` with `doctorsservice.WithHours` over the schedule service)
- ☑ Doctor schedule (implemented: `internal/schedule`, pure slot computation in `internal/schedule/slots`): `GET|PUT /doctors/{userId}/hours`, `GET|POST /doctors/{userId}/leaves`, `DELETE /leaves/{id}`, `GET /doctors/{userId}/availability`, `GET /doctors/{userId}/slots`. Existing appointments plug in with `scheduleservice.WithAppointments` in #13
- ☐ Doctors later: public mobile `GET /doctors/{facilityId}/{userId}/slots` (reuse `schedule/service.Slots`)
- ☑ Appointments calendar (implemented: `internal/appointments`, #13): `GET /appointments`, `GET /appointments/counts`, `POST /appointments` (with `Idempotency-Key`), `GET|PATCH|DELETE /appointments/{id}`; `next_appointment_at` and `last_visit_date` on `GET /patients`. The overlap rule is a database exclusion constraint; schedule slots and `affected_appointments` use the real appointments through the adapters in `cmd/api/scheduling.go`. The patient app reuses `appointments/service.Book` and `CancelAppointment`
- ☑ Appointments status flow (#14): `POST /appointments/{id}/status` (state machine in `appointments/domain`)
- ☑ Appointment requests (implemented in `internal/appointments`, #15, migration 000019): `GET /appointment-requests` (with `pending_total`), `POST /appointment-requests/{id}/approve|decline`; the patient app creates requests with `appointments/service.CreateRequest` (#27) and the expiry job runs in-process every 10 minutes. The push to the parent plugs in with `service.WithRequestNotifier`
- ☐ Booking (mobile): `POST /bookings`, `GET /bookings`, `PATCH /bookings/{id}/cancel`
- ☑ Visits and queue (implemented in `internal/appointments`, #14, migration 000018): `GET /visits`, `POST /visits/{id}/check-in|call|back-from-lab|complete`, `GET /queue/board` (ETag/304, short names only), `GET|PUT /queue/call-settings`. Vitals and lab counts on `GET /visits` plug in through `service.WithVisitExtras` when records and labs exist; the lab transitions `in_room to at_lab` run through the status endpoint until the labs module calls the service
- ☑ Records, visit vitals and diagnoses (implemented in `internal/records`, #16, migrations 000020-000021): `PUT|GET /visits/{id}/vitals`, `GET /patients/{id}/vitals`, `GET /icd10`, `GET /icd10/{code}`, `POST|GET /patients/{id}/diagnoses`, `PATCH|DELETE /diagnoses/{id}`; the ICD-10 seed is a curated set, the full WHO list is a follow-up; the `GET /visits` vitals badge is wired through `WithVisitExtras` (see `docs/design/records.md`)
- ☑ Records, visit notes and chart summary (implemented in `internal/records`, #17, migration 000022): `POST|GET /patients/{id}/records`, `GET|PATCH /records/{id}`, `POST /records/{id}/sign|addenda`, `GET /records/draft-count`, `GET /patients/{id}/chart-summary`; medicines, labs and immunizations in the chart summary are empty until those modules exist (see `docs/design/records.md`)
- ☑ Records, sketches and odontogram (implemented in `internal/records`, #18, migration 000023): `POST|GET /patients/{id}/sketches`, `GET|DELETE /sketches/{id}`, `GET|PUT /patients/{id}/odontogram`, `GET /patients/{id}/odontogram/revisions`; sketch images are files of the files module, `sketch_ids` on `GET /records/{id}` is wired (see `docs/design/records.md`)
- ☑ Records, ECG, trends and specialty data (implemented in `internal/records`, #19, migration 000024): `POST|GET /patients/{id}/ecg`, `GET|PATCH /ecg/{id}`, `POST /ecg/{id}/review`, `GET /patients/{id}/trends`, `POST|GET /patients/{id}/specialty-data`; `lab:*` trends read the labs module's stored values through `domain.LabSeries` since #21 (see `docs/design/records.md`)
- ☑ Prescriptions, draft and sign (implemented in `internal/prescriptions`, #22, migration 000027): `POST|GET /prescriptions`, `GET|PUT|DELETE /prescriptions/{id}`, `POST /prescriptions/{id}/sign`, `POST /prescriptions/{id}/void`, `GET /patients/{id}/medications`; the chart summary `current_medicines` and the note's `prescription_ids` are wired (see `docs/design/prescriptions.md`). The print PDF (#25) is not part of #22
- ☑ Prescribing safety and reference data (implemented in `internal/prescriptions`, #23, migration 000028): `POST /prescriptions/check`, `GET /prescriptions/frequent`, `GET /formulary`, `GET /compound-agents`, `GET /prescription-templates`; the same engine runs on `POST /prescriptions/{id}/sign` (see `docs/design/prescriptions.md`)
- ☑ Pharmacy hand-off (implemented in `internal/prescriptions`, #24, migration 000029): `GET /pharmacies`, `GET /pharmacy/prescriptions`, `GET /pharmacy/prescriptions/{id}`, `POST /pharmacy/prescriptions/{id}/{verify|return|ready|collect}`, `POST /prescriptions/{id}/resend`; `accepts_prescriptions` in `PUT /facilities/current/settings` (see `docs/design/prescriptions.md`)
- ☑ Printable PDFs (implemented in `internal/printing` on `internal/platform/pdf`, #25, ADR 0007, no migration): `GET /prescriptions/{id}/pdf`, `GET /pharmacy/prescriptions/{id}/pdf`, `GET /lab-results/{id}/pdf`, `GET /lab-orders/{id}/requisition.pdf`, `GET /patients/{id}/summary.pdf`, `GET /ecg/{id}/pdf`; no QR, trace image or immunizations yet (see the ADR)
- ☑ Doctor directory for the patient app (implemented in `internal/directory`, #26, migration 000030): `GET /directory/doctors`, `/directory/doctors/specialties`, `/directory/doctors/{id}`, `/directory/doctors/{id}/reviews`, `/directory/doctors/{id}/slots`. Deviation from the issue: the paths carry the `/directory` prefix because `GET /doctors` and `GET /doctors/{userId}/slots` already belong to the staff web app; the response shapes are as specified. `patient_count` and `avatar_url` stay null, `rating` is null until reviews can be written (post-MVP)
- ☑ Patient app bookings (implemented in `internal/appointments`, #27, migration 000031): `POST /bookings`, `GET /bookings`, `GET /bookings/{id}`, `PATCH /bookings/{id}/cancel`, `POST /bookings/{id}/check-in`, `GET /bookings/{id}/queue`. Slots are validated against the directory's grid; the family member must belong to the account; a booking is an `appointments` row with source `booking`, an unlinked `requested_patient` snapshot, a fee snapshot, the reason code and note. Deviations from the issue: `Idempotency-Key` follows the platform middleware (replay answers the original 201 with `Idempotent-Replayed: true`, reuse with another body is 422 `idempotency_conflict`); the list cursor is an opaque offset; the app check-in does not link a patients row (the front desk does on arrival); `video` bookings are accepted for doctors with a video fee, the video session itself is post-MVP; `shared_note` is always null
- ☑ Family member ↔ facility patient links (implemented in `internal/links`, #28, migration 000032): `POST|GET /family-members/{id}/patient-links`, `DELETE /family-members/{id}/patient-links/{linkId}`; staff side `POST /appointments/{id}/link-patient`, `POST /patients/{id}/link-codes`, `DELETE /patients/{id}/link`, and `GET /patients/{id}` gains `linked`. `links.Resolver.PatientsFor(userID, memberID)` is the one access rule for every `/me` and `/kia` endpoint (`linkstest.CheckAccessRule` is the shared test). Deviations from the issue: claim attempts are counted in Postgres (`patient_link_attempts`, under a per-account advisory lock) instead of Redis because the API has no Redis dependency; link-at-check-in needs `consent: true` for an existing patient too (`create.consent` covers a new record); the optional backfill of `patients.user_id` is not included; `POST /patients/{id}/link-codes` and the clinic unlink are open to admin, doctor, nurse and staff
- ☑ Labs, catalog and orders (implemented in `internal/labs`, #20, migration 000025): `GET /lab-catalog`, `GET|POST /lab-destinations`, `POST|GET /lab-orders`, `GET /lab-orders/{id}`, `POST /lab-orders/{id}/cancel`; `GET /visits` lab counts, `waiting_for_labs` and the note's `lab_order_ids` are wired (see `docs/design/labs.md`)
- ☑ Labs, results and review (implemented in `internal/labs`, #21, migration 000026): `GET /lab-results`, `GET /lab-results/{id}`, `PUT /lab-results/{id}/result`, `POST /lab-results/{id}/review`, `GET /patients/{id}/lab-values`; the records `LabSeries` (`lab:<analyte>` trends) and chart `recent_lab_results` / `pending_lab_results` are wired, orders become `completed`, and the visit returns `at_lab` to `back_from_lab` with the last held result (see `docs/design/labs.md`). A report PDF is not part of #21

## Phase 3 — Patient app
- ☑ `PUT /me/profile` (name, phone, avatar, language; `phone_verified` resets when the phone changes and is set by `/me/phone/verify`)
- ☑ Family members (implemented: `internal/family`): `GET|POST /family-members`, `GET|PUT|DELETE /family-members/{id}`, `PUT /family-members/{id}/nik`
- ☐ `/me/records`, `/me/lab-results`, `/me/prescriptions`, `/me/vitals`, `/me/medications` (need the records, labs and prescriptions modules)
- ☐ Link a family member to a facility's patient record (`patients.user_id` is ready), BPJS card active status (needs BPJS integration)
- ☐ KIA: `/kia/growth`, `/kia/immunizations`, `/kia/antenatal`
- ☐ Chat: `/conversations`, `/conversations/{id}/messages`, WebSocket `/ws`
- ☐ `GET /medicines`

## Phase 4 — Business
- ☐ Billing: `/bills`, `/tariffs`, `/recap`, `/subscription`
- ☐ Documents: `/documents` (sick notes etc.), public `GET /documents/verify/{code}`
- ☐ `GET /dashboard/stats` (per role)

## Phase 5 — Advanced (post-MVP)
Pharmacy (inventory, procurement, controlled drugs), inpatient (ward, surgery, discharge), emergency, accounting/tax, compliance (incident, waste, infection, SatuSehat reporting).

## MVP definition
Phases 1–3 minus advanced records (ECG, odontogram, sketches). Ship that to the first clinics; add the rest from feedback.
