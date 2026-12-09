# Records module (Phase 2 #16 and what builds on it)

Module `internal/records` (domain / service / store / http / `recordstest`). #16 adds visit vitals, ICD-10 diagnoses
and the ICD-10 catalog. Later issues extend the same module instead of adding new ones:

| Issue | Adds | Where it plugs in |
|---|---|---|
| #17 notes and chart summary | notes and addenda, the aggregated chart read | new `domain/notes.go`, `service/notes.go`, `store/notes.go`, new routes in `http`; the summary calls `VitalsForVisits`, `ListDiagnoses` and `PatientVitals` of the same service |
| #18 sketches | sketch records | same layout; files go through a consumer-side port like `Visits` |
| #19 ECG | ECG records | same layout |
| #30 patient-app reads (`/me/...`) | `...ForSelf` service methods | follow `docs/api-conventions.md` (separate method, relationship check, audit, isolation test); never reuse the facility-scoped methods |

Conventions to keep: the service owns role checks, facility scoping and audit rows (`Service.record`, ids only);
the `Store` interface in `service/service.go` is the union of the per-area ports in `domain`, so a new area adds
one port and one embed; cross-module reads use consumer-side ports (`domain.Visits`, `domain.Patients`) with
adapters in `cmd/api/records.go`.

## Decisions taken for the open questions of #16

- **ICD-10 dataset**: migration `000021_icd10_seed.up.sql` ships 197 commonly used codes (every code of the web app's
  sample catalog plus other primary care codes) with WHO ICD-10 (2010) style English names, plain Indonesian names
  and the WHO chapter as `group`. This is a curated set, **not the full WHO list**. Loading the full licensed set
  (and a clinician review of the Indonesian names) is a follow-up; it is an additive migration, nothing else changes.
  `icd10_codes` is a global table (no `facility_id`): public reference data, a documented exception to the tenant rule.
- **Children's flag ranges**: adult thresholds, as in the web app. Age bands need a clinical reviewer (follow-up).
- **Unknown ICD code**: a well formed code that is not in the catalog is `422 unknown_icd10`, so claims never fail
  later. With the curated seed this means rare codes are rejected until the full set is loaded; a doctor can still
  record a working diagnosis without a code.
- **Billing access to codes**: not through these endpoints. `diagnoses.CodesForVisit` is not built yet.
- **Vitals after the visit is done**: `409 visit_closed` (done, cancelled, no_show). Amendments are post-MVP.
- **`primary_exists`** follows the partial unique index of the issue: one non-removed primary per visit, whatever its
  status (a resolved primary still holds the slot until it is removed).
- **Search**: ranks in SQL (`code_norm`, `pg_trgm` indexes on the lower-cased names). The ranking port of the web
  `searchIcd10` lives in `domain.RankIcd10`; a store test asserts that SQL and the port agree on the whole seed.
  The name of the requested `lang` is searched (not both). A query made only of dots and spaces matches nothing
  (the web version would prefix-match every code).

## Behaviour worth knowing

- Vitals need a visit with a registered patient (`409 visit_no_patient` before check-in of a patient-app booking).
  Any doctor or nurse of the facility may record, not only the visit's own doctor.
- `PUT /visits/{id}/vitals` replaces the set; the previous set is copied to `visit_vitals_history` (append-only,
  enforced by a trigger) in the same transaction. Two simultaneous first saves give one 201 and one replacement.
- `PATCH /diagnoses/{id}` is last-write-wins for concurrent edits of the same diagnosis. Moving to `resolved` sets
  `resolved_on` (default today, facility local); moving away clears it.
- Removing a diagnosis is soft (`removed_at/by/reason`); removed rows are never returned unless `include_removed=true`.
- Audit rows (`vitals.write|read`, `diagnosis.create|read|update|remove`) carry actor, role, facility, patient id and
  resource id only; the ICD-10 catalog is public data and is not audited.

## GET /visits wiring (the #14 follow-up)

`appointments/service.WithVisitExtras` is implemented by `visitExtras` in `cmd/api/records.go` (it calls
`records/service.VitalsForVisits`, one query for the whole page). `newClinicalStack` builds schedule, appointments,
patients and records and connects them; main and `cmd/api/records_wiring_test.go` both use it. Lab counts stay `0/0`
until the labs module (#20) adds its half to the same adapter.

## Visit notes and chart summary (#17)

Files: `domain/notes.go` (types, allow-list, `NotesStore` port, consumer ports `Doctors`, `VisitLinks`), `service/notes.go` and
`service/chart.go`, `store/notes.go`, `http/notes.go`, fakes in `recordstest/notes.go`. Migration `000022_records_notes`
(`encounters`, `encounter_addenda`, `encounter_revisions`).

Decisions taken for the open questions of #17:

- **Who reads**: any doctor of the facility, always audited (`record.read`, `record.list`, `record.chart_read`). Only the
  author edits or signs; any doctor may add an addendum. The admin gets 403 (no break-glass flow yet).
- **Diagnosis on sign**: not required. The client warns; the billing/claim side enforces it.
- **No hard delete**: nothing deletes an encounter. The database enforces it: a signed `encounters` row rejects UPDATE and DELETE
  (trigger), `encounter_addenda` and `encounter_revisions` are append-only. Retention length is for legal to confirm.
- **Version lock**: `PATCH` and `sign` are one guarded `UPDATE ... WHERE version = $n AND status = 'draft'`; no read-then-write.
  Sign bumps the version (so `signed` is version n+1). A repeated sign with the same version is a replay: it returns the signed
  record and (when asked) retries finishing the visit, with no second audit row.
- **Sign and complete the visit**: the issue allows "same transaction or compensates". The visit belongs to the appointments
  module, so it is two steps through the `Visits.Complete` port (adapter in `cmd/api/records.go` calls
  `appointments/service.Complete` as the signing doctor). The signature is never rolled back; if finishing the visit fails the
  response is 409 `visit_not_completed` and repeating the same sign request retries only the visit. A visit that is already
  done counts as completed. The visit's own doctor rule of the appointments service applies: a doctor who signs a note on
  a colleague's visit gets `visit_not_completed` (use `complete_visit: false` for that case).
- **Revisions**: one row on sign and on every 10th version (`domain.RevisionEvery`), written in the same transaction as the update.
- **Autosave audit throttle**: `encounters.last_audit_at` is claimed with a conditional UPDATE, so at most one `record.update` row
  per record per minute holds even with several app instances. Sign, create, addendum and reads are always audited.
- **Draft count** is not audited (own work counts, no patient data, polled by the dashboard).
- **`date`** of a history row is the facility-local day of the visit (of the note when it has no visit).
- **Title**: primary diagnosis title, else the first line of the chief-complaint section, cut to 80 characters. The store returns
  the section text (first 500 characters); the service builds the title.
- **`active_diagnoses`** in the chart summary lists every non-removed diagnosis (resolved ones included, as in the issue's
  example), newest first, at most 20.

What the chart summary and `GET /records/{id}` cannot fill yet (they answer empty, not an error):

| Field | Needs | How it plugs in |
|---|---|---|
| `current_medicines` | prescriptions module | add a consumer port to `Service`, extend `service.Chart` and the handler |
| `recent_lab_results`, `pending_lab_results`, `open_visit.waiting_for_labs` | labs module (#20) | same; the `OpenVisit` adapter in `cmd/api/records.go` is where the lab count joins |
| `immunizations` (`null`) | mobile immunization module | same |
| `prescription_ids`, `lab_order_ids` of `GET /records/{id}` | prescriptions, labs | extend `recordsLinks` in `cmd/api/records.go` (it already answers `sketch_ids`, #18) |
| `alerts` | only allergies of the patient profile | other kinds (interaction, condition) come with prescriptions |

## Sketches and odontogram (#18)

Files: `domain/sketch.go`, `domain/odontogram.go`, `service/sketches.go`, `service/odontogram.go`, `store/sketches.go`, `http/sketches.go`,
fakes in `recordstest/sketches.go`. Migration `000023_records_sketches_odontogram` (`sketches`, `odontogram_revisions`).
The `Store` got two more ports (`SketchStore`, `OdontogramStore`); nothing else was restructured.

Decisions taken for the open questions of #18:

- **Flattened image plus pins** (no vector strokes), as the proposal says.
- **One current chart per patient** with revisions linked to visits (optional `visit_id`), as proposed. The current chart is the highest revision.
- **Files**: the image goes through the consumer-side port `domain.SketchFiles` (adapter `recordsFiles` in `cmd/api/records.go`, built on
  `files/service`: new `Uploaded`, plus the existing `Attach` and `Get`). The image must be the caller's own ready, unattached file of purpose
  `sketch`, PNG or JPEG, at most 2 MB (the files module allows 20 MB and PDF for that purpose, so the records service narrows it). Every
  file problem is the same 422 `image_file_id`, so ids cannot be probed. Creating the sketch inserts the row, then claims the file
  (`Attach`, `attached_to_type = 'sketch'`); a lost race discards the row (nobody saw it). One file, one sketch (unique `file_id`).
- **Signed URL ownership**: `files/service.canRead` asks the registered authorizer for type `sketch`; main registers
  `records.CanReadSketchFile` (a doctor of the sketch's facility, sketch not removed). The files module audits the download
  (`file.download`). Other roles, other facilities and removed sketches get 404 from the files module.
- **URL lifetime**: the issue asks for 10 minutes. Signed URLs use the files module's single `FILES_URL_TTL` (default 5 minutes), which is
  shorter; no per-call TTL was added. Clients refetch (`image_url_expires_at` is returned).
- **Record, visit**: `visit_id` and `record_id` must belong to the patient (else 404). Only `record_id` means the note's visit. A mismatching
  pair is 422 on `record_id`. A signed record answers 409 `record_signed`; the insert locks the encounter row `FOR SHARE`, so a signature
  cannot slip in between the check and the insert (store test with parallel creates and a sign). Draft sketches (no record) are allowed.
- **Remove**: soft (`removed_at/by`), the row and the image stay. The creating doctor or an admin of the facility may remove; another doctor
  gets 403. A removed sketch is gone from lists, `sketch_ids` and the image URL.
- **Odontogram save**: one `INSERT ... SELECT` that only inserts while `base_revision` is the highest, plus the unique
  `(facility_id, patient_id, revision)`: of two simultaneous saves of one base exactly one wins, the other is 409
  `revision_conflict` with `current_revision`. No transaction. History is append-only (trigger). `healthy` teeth are accepted and dropped.
  `changed_teeth` is computed at save time and stored. An unchanged chart still makes a revision.
- **Audit**: `sketch.create|read|remove`, `odontogram.read|update`, ids only (pin count, revision number, visit id); never titles, pin text, teeth or notes.
  A list audits once per request (`count`).
- **Roles**: doctors only for everything, admin may additionally remove a sketch. The nurse, front desk and admin get 403 elsewhere.
- **VisitLinks**: `recordsLinks` in `cmd/api/records.go` implements `domain.VisitLinks` for `sketch_ids` (reads `SketchIDsForVisit` of the
  records store; wiring test `cmd/api/sketches_wiring_test.go`). Prescriptions and lab orders join in the same adapter later.
- **No files module wired** (`newClinicalStack(..., files=nil)`): sketch endpoints answer 503 `files_unavailable`; the odontogram works.
