# Labs (Phase 2 #20: catalog and orders)

Module `internal/labs` (domain / service / store / http + `labstest` fakes), migration `000025_labs_catalog_orders`.
Results and review (#21) and the patient-app reads (#30) extend the same module: add files next to these, methods to
`service.Service` and ports to `domain.Store`; `lab_results` already exists with one row per ordered test and only
carries the order-time columns (#21 adds the result columns with its own migration).

## Data

- Global reference tables `lab_tests` and `lab_analytes` (no `facility_id`, read-only for tenants), seeded with the eight
  tests and analytes of the web seed. Codes: `CBC`, `CRP`, `URINALYSIS`, `GLUCOSE`, `STOOL`, `ALLERGEN_PANEL`, `DENGUE_NS1`, `LFT`.
- `facility_lab_tests (facility_id, test_code, enabled, price_idr)`: per-facility switch and price override. The effective
  price is the override, else the standard price. There is no endpoint to edit it yet (open question: billing `tariffs`
  may own prices; then `price_idr` comes from a billing port instead).
- `lab_destinations`: outside labs an admin added; the three global suggestions are fixed in code.
- `lab_orders`, `lab_results`; `lab_counters (facility_id, kind, year)` gives `ORD-yy-nnnnnn` and `LAB-yy-nnnnnn`. The
  counter row is locked inside the order transaction, so numbers are gapless and unique under concurrency (unique
  indexes are the backstop).

## Rules and decisions

- Only doctors create orders. A doctor sees the facility's orders; staff may read one order (to print the requisition) but
  not list. Cancel: the ordering doctor or an admin.
- `wait_for_visit` is honoured when the order is internal, the visit is `in_room` and it is the ordering doctor's own
  visit (the appointments service lets doctors move only their own visits). Otherwise the order is created with
  `wait_for_visit: false` and `warnings: ["visit_not_in_room"]`.
- Item `bpjs_covered` is the test's flag AND a BPJS patient AND an internal order (an outside lab bills itself).
- Ordering is one database transaction (order, items, counters). The visit move, billing and notification follow it; a
  failure of the audit row, the move or the bill cancels the new order (and releases the visit) so nothing half-made stays.
- Cancelling is atomic against result entry (`SELECT ... FOR UPDATE` on the order). The visit returns `at_lab` to
  `in_room` only when no other open order still holds it. Cancelling a cancelled order is a no-op 200.
- `GET /visits` `labs`: `total` = non-cancelled orders of the visit, `pending` = those with an item still waiting for a
  result. Chart `open_visit.waiting_for_labs` = the same `pending`. The note's `lab_order_ids` = non-cancelled orders.

## Results and review (Phase 2 #21, migration `000026_labs_results_review`)

`lab_results` gets `result_values jsonb` (array of `{analyte_code, name, value, unit, ref_low, ref_high, flag}`: range and
unit are a **snapshot** taken at entry, so a catalog change never rewrites history), `flag` (`normal`|`abnormal`|null),
`lab_comment`, `result_file_id`, `collected_at`, `resulted_at`, `entered_by/at`, `reviewed_by/at`, `interpretation`, and
the indexes of the issue. Deviations from the issue text: the column is `result_values` (`values` is a SQL keyword), and
there is no `visit_hold` copy: the hold of a result is read from its order (`lab_orders.wait_for_visit`), one source of
truth that cannot drift when an order is cancelled.

- **Flags are server-side only.** `domain.ValueFlag` (`low` below `ref_low`, `high` above `ref_high`, the limits are normal)
  and `domain.ResultFlag` (abnormal if any value is not normal, else normal when values exist, else the assessment, else
  none) are pure and table-tested. Request bodies reject unknown fields, so a client `flag` is a 400.
- **Who enters what.** Internal results: nurse, admin. Outside-lab documents: nurse, staff, admin. A doctor never enters;
  only a doctor reviews (any doctor of the facility); staff cannot list or read results. Saving again is allowed until the
  review (typing slips); after review it is final in the MVP (409 `already_reviewed`, amendments later).
- **Rules.** Numeric internal test: every catalog analyte (422 `values_incomplete`); test read by eye: `assessment`
  (422 `assessment_required`); outside lab: `result_file_id` (422 `file_required`; an earlier file is kept when a re-save
  sends none), any subset of values. Values: known analyte, once each, finite and >= 0. The document must be a `lab_result`
  upload of the caller, PDF/JPEG/PNG, at most **5 MB** (the files module allows 20 MB for this purpose; labs enforces its
  own limit). The file is claimed (attached to the result) before the result points at it.
- **Lists.** Cancelled results are never listed. Tabs: `pending` (waiting or sent), `to_review` (resulted, not reviewed),
  `abnormal` (to review and flagged abnormal: once reviewed a result shows as Reviewed, as in the web label), `reviewed`;
  `counts.all = pending + to_review + reviewed`. Counts ignore the page and the status tab, not the other filters. Rows are
  keyed by result time (order time while pending).
- **Visit return and order completion** are decided inside the entry transaction. Lock order for every writer: the visit's
  advisory lock (`pg_advisory_xact_lock` on the visit id, only for orders tied to a visit), the order row, the result row.
  The advisory lock makes the holders of one visit take turns, so of two nurses entering the last two held results exactly
  one sees the other already in and gets `LastHeld`; the order lock serializes the tests of one order, so exactly one
  completes it (`lab_orders.status = completed`). Order cancelling already took the order row first, so there is no cycle.
  The visit move itself (`Visits.BackFromLab`, appointments service) runs after the commit; if it fails the entry is
  reported as an error and saving the same entry again repeats the move (a re-save of the last held result reports
  `LastHeld` again). Only one held order per visit is possible through the API (a second order on an `at_lab` visit gets the
  `visit_not_in_room` warning), so the multi-result race is between the tests of one order.
- **Notification.** An `abnormal` result calls `domain.Notifier.AbnormalResult` (ordering doctor, result id) once per
  change to abnormal; the optional notifier is still not wired, delivery and the `abnormalLabs` preference belong to the
  notifications module.
- **Audit.** `lab.result.list` (filters, count), `lab.result.read`, `lab.result.enter`, `lab.result.review`,
  `lab.value.read` (patient id): ids and test codes only, never values, comments or interpretations.
- **Chart and trends.** `cmd/api/labs.go` `recordsLabs` implements the records `LabSeries` (`lab:<analyte>` trends: stored
  snapshot values, the unit of the day) and `LabChart` (`recent_lab_results`: the five newest resulted tests with the
  facility-local day, flag and reviewed; `pending_lab_results`). The seeded catalog has no HbA1c yet, so `lab:hba1c`
  answers an empty series until a test with that analyte is added to the catalog.
- **Files.** `labsFiles` adapts the files service; the `lab_result` attached type is registered with an authorizer that
  lets doctors, nurses and admins of the result's facility download the document (the uploader always can; staff cannot).
  Without a files service an upload answers 503 `files_unavailable`.

## Ports and wiring (`cmd/api/labs.go`, `cmd/api/records.go`)

- `domain.Visits` (appointments adapter: read a visit, `Hold` in_room to at_lab, `Release` back), `domain.Patients`
  (patients adapter: payment type).
- Optional and **not connected yet**: `domain.Billing` (`WithBilling`: lab lines per test for internal orders, void on
  cancel; no billing module exists) and `domain.Notifier` (`WithNotifier`: urgent orders). Without them nothing is billed
  or announced.
- `domain.Visits` also has `BackFromLab`; `domain.Files` (`WithFiles`) is wired when the files service exists.
- `cmd/api/labs_wiring_test.go` (orders) and `cmd/api/lab_results_wiring_test.go` (results, visit return, chart, trends,
  documents, parallel entries) run the whole flow on real services and Postgres.
