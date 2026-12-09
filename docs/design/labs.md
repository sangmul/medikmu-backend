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

## Ports and wiring (`cmd/api/labs.go`, `cmd/api/records.go`)

- `domain.Visits` (appointments adapter: read a visit, `Hold` in_room to at_lab, `Release` back), `domain.Patients`
  (patients adapter: payment type).
- Optional and **not connected yet**: `domain.Billing` (`WithBilling`: lab lines per test for internal orders, void on
  cancel; no billing module exists) and `domain.Notifier` (`WithNotifier`: urgent orders). Without them nothing is billed
  or announced.
- The records `LabSeries` trend port belongs to #21 results.
- `cmd/api/labs_wiring_test.go` runs the whole flow on real services and Postgres.
