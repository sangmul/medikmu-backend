# Design: doctors, schedules, appointments and booking

Status: **proposal**, section 6 decided (defaults in bold). Doctors (#11), schedule (#12) and the staff calendar (#13: `internal/appointments`,
migration 000017), visits (#14) and appointment requests (#15) are implemented; booking from the patient app (`/bookings`) is not.

Decisions taken in #13: status values are snake_case on the wire (`in_room`, `back_from_lab`, `no_show`); `open` walk-in blocks are
accepted by `POST /appointments` and never block booking; `reason` (200) and `note` (500) are separate fields; the overlap constraint
includes `facility_id` (a person can be a doctor in two facilities and neither may learn about the other's calendar); a doctor
cannot book or hand over a visit to another doctor (403); conflict errors carry only the other visit's id and local time, no names;
`Idempotency-Key` stores only successful (2xx) responses, so a failed attempt can be retried under the same key. Derived from `medikmu-web`
(`features/appointments`) and `medikmu_mobile` (`features/booking`, `visits`, `doctors`).

Decisions taken in #14 (visits and queue, migration 000018, in `internal/appointments`): a visit is the appointment row, so there is no
visits table; `facility_call_settings` holds the call templates and the facility `call_seq` counter (incremented in the same transaction as
each call, also a repeated call). Every status change is one guarded `UPDATE ... WHERE status = ANY(from)` plus an `appointment_events`
row, so concurrent check-ins or calls stay consistent; the state machine is `domain.CanTransition` and the dedicated actions add two
shortcuts (complete straight from `waiting`, call again from `in_room`). The front desk (`staff`) cannot call patients, a nurse cannot
complete a visit, a doctor calling or completing a colleague's visit gets 403 (other endpoints answer 404). `/queue/board` is polled
(ETag/304) and, deliberately, renders the announcement with the patient's short name ("Salsabila N.") so no full name is on a public
screen, which differs from the sample in the issue. It is not audited per poll. Check-in of a patient-app booking links the registered
patient (`patient_id` in the body) atomically with the status change; the date window is the appointment day plus or minus one day.

Decisions taken in #15 (appointment requests, migration 000019, in `internal/appointments`): a request is a row of `appointment_requests`
(not an appointment with a pending status), so the calendar, the overlap constraint and the queue never see a request. Defaults applied to the
issue's open questions: instant booking stays the default and requests are only for `outside_working_hours`, `new_patient` and `no_slot_chosen`;
the decline reason is optional (300 characters), shown to the parent and never audited; staff cannot create a request on a caller's behalf (they
use `POST /appointments`). `service.CreateRequest` is the entry point the patient app's `POST /bookings` (#27) calls; like `Book` it performs no
role check, the caller authorizes the account. Approve is one transaction (the guarded `UPDATE ... WHERE status = 'pending'` takes the row lock,
then the appointment insert with its first event, then the link): any failure (slot taken, leave, unknown patient) rolls the status back, and two
simultaneous approvals give one 201 and one 409 `request_resolved`. The booking rules are those of `Book` (`prepareBook`): a start in the past is
refused, leave blocks, working hours only warn. A new-patient request becomes an appointment of kind `new`. A doctor sees requests addressed to
them or to nobody and can approve either, but cannot hand the visit to a colleague; a colleague's request is 404. `pending_total` is one `COUNT`
of the facility's pending requests, independent of the doctor scope, the filter and the page. Requests expire (job every 10 minutes,
`ExpireRequests`, the one deliberately cross-facility query) when the preferred time has passed or after 7 days; expiry is audited as
`appointment_request.expire` with the system as actor. The parent is told through the optional `service.WithRequestNotifier` port (approve,
decline, expire); no delivery exists yet. `contact_phone` is returned to staff only and kept out of the audit log; the requested-patient snapshot
in responses omits the phone.

## 1. What the two apps expect

**Web (clinic staff):** a calendar (day/week/month) of appointments with a status flow
`booked → waiting → in-room → (at-lab ⇄ back-from-lab) → done`; "requests" waiting for approval; doctors' weekly working
hours and **leave** (blocks booking, lists visits someone must move); a doctor sees only their own visits, front desk/nurse
see everyone's; moving a visit is blocked by overlap and by leave, and only *warned* when outside working hours.
Visit kinds: `inperson`, `new` (new patient), `open` (an open slot, not a visit).

**Mobile (patient):** search doctors (filter by specialty), pick a family member, visit type (`inperson` or `video`), a time slot,
a reason; get a **booking code** like `AP-4821` (also a check-in QR); "My visits" shows upcoming and past; check in on the day.
Fees differ for in-person and video.

## 2. Model (sketch)

```
doctor_profiles   (facility_id, user_id)  PK  — specialty, bio, slot_minutes, fee_in_person, fee_video,
                                               bookable boolean, listed_publicly boolean
doctor_hours      (id, facility_id, user_id, weekday 0-6 (0 = Sunday, as Postgres DOW and Go time.Weekday; decided in #12), start_time, end_time, room)
doctor_leaves     (id, facility_id, user_id, from_date, to_date, reason)
appointments      (id, facility_id, doctor_user_id, patient_id NULL → patients,
                   booked_by_user_id NULL, family_member_id NULL,
                   starts_at timestamptz, minutes, kind, visit_type, status, reason, booking_code UNIQUE,
                   created_at, updated_at)
appointment_events(id, appointment_id, status, at, actor_id)             — audit of the status flow
```
Invariants enforced in the database, not only in Go: no two non-cancelled appointments of one doctor overlap
(`EXCLUDE USING gist (doctor_user_id WITH =, tstzrange(starts_at, ends_at) WITH &&) WHERE status <> 'cancelled'`,
needs `btree_gist`), so two patients can never take the same slot even under concurrency.

**Slots** are computed, not stored: doctor hours for the date, minus leave, minus existing appointments, cut into
`slot_minutes`, in the facility's time zone (Indonesia spans WIB/WITA/WIT, so `facilities.timezone` is needed; default `Asia/Jakarta`).

## 3. Endpoints (all under `/api/v1`)

Web / staff (active facility):
- `GET|PUT /doctors/{userId}/profile`, `GET|PUT /doctors/{userId}/hours`, `GET|POST /doctors/{userId}/leaves`, `DELETE /leaves/{id}`
- `GET /appointments?from=&to=&doctor=` (a doctor is auto-scoped to themselves), `POST /appointments`,
  `PATCH /appointments/{id}` (move), `POST /appointments/{id}/status` `{status}` (enforces the allowed transitions), `DELETE` = cancel
- `GET /appointment-requests`, `POST /appointment-requests/{id}/approve|decline`

Mobile / patient (personal context):
- `GET /directory/doctors?specialty=&q=` (public directory, only `listed_publicly`; the path as built, since `GET /doctors` is the staff list), `GET /directory/doctors/{id}`
- `GET /doctors/{facilityId}/{userId}/slots?date=`
- `POST /bookings` `{doctor, family_member_id, visit_type, starts_at, reason}` with `Idempotency-Key` → `{code, ...}`
- `GET /bookings` (mine), `PATCH /bookings/{id}/cancel`, `POST /visits/{id}/check-in`

## 4. Rules worth deciding now
- **Status transitions** are a small state machine in the service (`booked→waiting→in-room→at-lab→back-from-lab→in-room→done`,
  `booked→cancelled|no-show`), every change recorded in `appointment_events` and audited.
- **Idempotency**: `POST /bookings` takes `Idempotency-Key` so a retry on a flaky mobile connection never double-books.
- **Authorization**: staff see their facility only; a doctor only their own visits (like the web app); patients only their own bookings.
- **Leave**: adding leave over booked visits is allowed but returns the affected visits (the web app already works this way).

## 5. Suggested build order (about three small PRs)
1. Doctor profile + hours + leave + slot computation (pure, heavily tested), then `GET .../slots`.
2. Appointments for staff (calendar, status flow, overlap constraint, audit).
3. Mobile booking (`/bookings`, idempotency, check-in, directory).

## 6. Decisions needed (recommended default in bold)
1. **Does a booking confirm instantly or wait for the clinic to approve?** The web app has a "requests" list.
   **Instant for listed slots; "requests" only for a time outside working hours or a new-patient request.**
2. **When is a `patients` record created for a mobile booker?** **At check-in by the front desk**, from the family member's data
   with consent captured then. Creating it at booking would fill clinics' lists with no-shows.
3. **Who appears in the doctor directory?** **Opt-in per doctor (`listed_publicly`)**, searchable across facilities. The alternative is
   a private link/code per clinic.
4. **Video visits:** the app has `video` as a visit type, but a video provider is a separate integration (cost, privacy, recording).
   **Store the type and fee now; integrate a provider later.**
5. **Fees and payment:** **show fees only; no online payment in this phase** (needs a payment provider and accounting rules).
6. **Cancel and reschedule window** (for example free until 2 hours before)? **Cancel anytime until the visit starts; clinics may mark `no-show`.**
7. **Time zone:** **per-facility `timezone`, default `Asia/Jakarta`.**
