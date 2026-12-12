# Prescriptions module (Phase 2 #22 and what builds on it)

Module `internal/prescriptions` (domain / service / store / http / `rxtest`). Migration `000027_prescriptions`
(`prescriptions`, `prescription_items`, `prescription_events`, `prescription_counters`). #22 covers the document
lifecycle up to "sent". Later issues extend the same module instead of adding new ones:

| Issue | Adds | Where it plugs in |
|---|---|---|
| #23 safety checks, compounds, formulary (done) | the safety engine, formulary and compound agents, templates, frequent medicines, the live check endpoint | `domain/safety` (pure rules) behind `service.NewSafety` (`domain.SafetyChecker`, wired with `WithSafety`); `Sign` runs it, blocks on stop-level issues (422 `safety_check_failed`) and stores the issues in `safety_snapshot`; the reference data is `domain.Reference` (`WithReference`) |
| #24 pharmacy hand-off | `GET /pharmacies`, the pharmacy queue and the statuses after `sent_to_pharmacy` | implement `domain.Pharmacies` (`service.WithPharmacies`); the pharmacy statuses already exist in the CHECK and in `domain`; add columns and endpoints in a new migration. The pharmacy facility reads only through its own endpoints, never by loosening the `facility_id` filters here |
| #25 PDF | `GET /prescriptions/{id}/pdf` | reads `service.Get` |
| #31 patient app | `/me/prescriptions`, `/me/medications` | add `...ForSelf` service methods with a relationship check; `service.CurrentMedicines` (no audit, no role) is the shared projection, the caller audits |

## Decisions taken for the open questions of #22

- **Number at signing**, not at draft creation: `RX-{yy}-{seq6}` from `prescription_counters`, incremented inside the signing
  transaction (the row lock serializes signers of one facility, a rolled back signature rolls the counter back: no gaps, no
  duplicates). The year is the facility-local year. A draft has `number: null`.
- **`complete_visit`** is an optional flag, default false, as proposed. The visit belongs to the appointments module, so it is a second step
  after the signature, through the `Visits.Complete` port (as the signing doctor; the appointments own-visit rule applies). The signature is
  never rolled back: if finishing the visit fails the answer is 409 `visit_not_completed` (the prescription is signed; complete the visit with
  `POST /visits/{id}/complete`). `complete_visit: true` on a prescription without a visit is a 422.
- **Visit-less prescriptions** are allowed (`visit_id` null). A given visit must be a visit of the same patient in the same facility
  (404 for another facility, 422 for another patient's visit) and not cancelled or a no-show (409 `visit_closed`). A finished visit still accepts one.
- **Electronic signature**: `signed_at` plus the doctor identity only (no TTE). The signing PIN of the auth module proves the doctor is present:
  the sign request carries a single-use `signing_token` (from `POST /me/signing-pin/verify`) or the `signing_pin`, one is required. This
  is an addition to the request body of the issue. The port is `domain.Signer` (adapter `rxSigner` in `cmd/api/prescriptions.go`, built on
  `auth/service.AuthorizeSigning`); without a signer signing fails closed (503 `signing_unavailable`). The token is consumed last, after the
  state, destination and safety checks, so a refused request does not burn it.
- **Resend after a pharmacy return** is not part of #22 (it belongs to #24 with `returned_to_doctor`).
- **Nurse and pharmacist** get 403 on every endpoint. An admin may read, list and void but not write.

## Behaviour worth knowing

- **A draft is private to its author**: another doctor or an admin gets 404 for it (read, update, delete, sign, void) and never sees it
  in lists. This is stricter than "any doctor of the facility may read" of the issue, which then applies to signed prescriptions.
- **Signed means immutable**, also in the database: triggers refuse editing, deleting or adding lines of a non-draft prescription, changing
  the patient, doctor, visit, weight or number, and updating events. A signature is one guarded transaction (row lock, status draft,
  `updated_at` unchanged since the checks ran, number, update, event). A draft edited between the checks and the signature gives 409
  `rx_changed` (review and sign again).
- **Void**: from `signed`, `sent_to_pharmacy` and `returned_to_doctor`; `preparing` and `ready_for_pickup` are 409 `rx_in_preparation`,
  `collected` is 409 `rx_collected`, a draft is 409 `rx_not_signed` (delete it instead). Voiding a void prescription succeeds and changes
  nothing. The reason (at most 200 characters) is stored on the prescription, not in the audit row.
- **Weight**: a given `weight_kg` is rounded to one decimal and needs `weight_source`; without one the latest measured weight of the patient
  is used (`records/service.LatestWeightKg` through `domain.Weights`, no audit of its own), or none.
- **Validation** reports every problem at once with keys such as `items[1].compound.ingredients[0].amount`. `name`, `dose`, `frequency`
  and `duration` are required on a line; compound `amount` is a positive decimal string (comma accepted, at most 100 for `ointment_or_cream`).
  Limits: 20 lines, 12 ingredients, text lengths as in the migration.
- **Current medicines** (`GET /patients/{id}/medications`, chart summary): one entry per line of the patient's non-draft, non-void
  prescriptions signed in the last 90 days, newest first; `ends_on` is `since` plus a duration that reads "3 days", "2 weeks" or "1 month" (a month is
  30 days), else null (it is a hint: courses that have ended are still listed until they are 90 days old, so a client can grey them out); badge `new` (signed in the last 7 days),
  `as_needed`, else `active`. `returned_to_doctor` counts as signed, as the issue says. The same projection answers the records module
  (`CurrentMedicines`, no audit, no role check: the caller audits) and later `/me/medications`.
- **`prescription_ids` of a visit note** list the signed, not void prescriptions of the visit (drafts are private).
- **Audit rows** (`rx.create|update|delete|sign|send|void|read|list`, `medication.read`): actor, role, facility, patient and prescription id,
  counts, the number, the destination kind and the pharmacy id. Never medicine text, names or the void reason. A draft whose `rx.create` row
  cannot be written is discarded; for the other writes the audit row follows the change and a failure is returned to the caller.
- **Idempotency-Key** works on `POST /prescriptions` and `POST /prescriptions/{id}/sign`. Without a key, signing twice is 409 `rx_signed`.
- **Transactions** never call the pool: each store transaction uses only its own connection and the read-back happens after it ends.
  The store tests run the signing, edit and void paths in parallel on a pool of 2 connections.

## Not wired yet (honest list)

- **Pharmacy directory** (#24): `domain.Pharmacies` is not connected, so `destination.kind: "pharmacy"` always answers 422 `pharmacy_not_found`
  in the running API; the `sent_to_pharmacy` path (status, `rx.send` audit row, destination columns) is tested with a fake directory and in the store.
  `pharmacy_id` is the pharmacy facility's id (`prescriptions.pharmacy_facility_id`). The pharmacy fields of `GET /prescriptions/{id}`
  (`verified_by_name`, `verified_at`, `ready_at`, `return_reason`, `pharmacy_note`, `collected_by`) are `null` until #24 fills them.
- **`GET /prescriptions` filters** use facility-local days of creation (`from`, `to`).

## Safety engine and reference data (#23)

- **One function.** `domain/safety.Check` is pure (no I/O, no clock). `service.Safety` loads the reference rows a request needs and calls it; both
  `POST /prescriptions/check` and `POST /prescriptions/{id}/sign` go through the same `domain.SafetyChecker`, so signing refuses whatever the live check
  calls a stop. Rules (stable `code`): `penicillin_allergy`, `min_age`, `duplicate_therapy`, `compound_empty`, `amount_missing`, `max_dose_exceeded`,
  `ingredient_also_prescribed` (stop) and `weight_unknown` (warning). The check output is `severity` `stop|warn`; the sign response keeps its
  `item_index`/`level` shape (`stop|warning`).
- **Interactions are not checked**, and the check response says so (`not_checked: ["interactions"]`). There is no licensed interaction dataset yet; the
  web's "No drug interactions" message must not be shown.
- **Rules worth knowing.** A dose is `amount x doses_per_day / weight_kg`, rounded to one decimal like the web, and a dose equal to the maximum passes;
  topical forms are skipped; `doses_per_day` wins over the frequency text, which is parsed only as "once", "twice", "N times" (a frequency that is not
  a fixed number is simply not dose-checked, and no "doses in range" is claimed for it). Duplicate therapy needs a `medicine_code` (two lines with the same
  `active_ingredient`); free text lines are not judged. The ingredient clash matches the first word of the name like the web. Age is in completed years.
  Allergy matching is a case-insensitive substring "penicillin" on `patients.allergies[]`; a coded allergy catalog is a follow-up.
- **Lenient live check.** The compose screen is half-filled, so an empty compound or a missing amount are findings, not 422s; only shape and limits are
  validated. Signing still validates the saved draft strictly.
- **Global reference tables** (`medicines`, `compound_forms`, `compound_agents`, `prescription_templates`, migration 000028) are a documented exception to
  the tenant rule: no patient or facility data, read-only for the API. Doctor-owned templates carry `facility_id` and `owner_user_id` (a CHECK ties scope to
  both) and are listed only to their owner; creating them is post-MVP. `medicines` is meant to be shared with the patient app's `GET /medicines` (Phase 3) and
  pharmacy inventory (`medicine_code`). The seeded maximum doses come from the web and need a clinical pharmacist's review before production.
- **Frequent medicines** count the calling doctor's lines of signed, not void prescriptions in the last 7, 30 or 365 days, compound lines excluded, scoped
  to the facility (index `prescriptions_doctor_signed_idx`).
- **Formulary with `patient_id`** annotates `blocked` and `unsuitable` from that patient's allergies and age; a patient of another facility is a 404, so
  nothing leaks. `stock` is filled through the optional `domain.Stock` port (`WithStock`, for the in-house pharmacy); it is not wired yet, so it is null.
- **Roles.** Doctor: everything. Pharmacist: `GET /compound-agents` only. Nurse and admin: none of these endpoints.
- **Audit.** `rx.check` (patient id, line and issue counts) and `rx.formulary_read` (only with `patient_id`; patient id and result count). Never lines, names,
  queries or messages. Reference reads without a patient write nothing.
