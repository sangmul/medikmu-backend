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
