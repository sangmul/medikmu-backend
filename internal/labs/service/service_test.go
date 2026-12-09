package service_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/labs/labstest"
	"github.com/sangmul/medikmu-backend/internal/labs/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	facA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen = "c0000000-0000-4000-8000-00000000000c"
	patBpj = "c0000000-0000-4000-8000-0000000000c2"
	patBob = "c0000000-0000-4000-8000-0000000000bb"
	visKen = "d0000000-0000-4000-8000-00000000000d"
	visBpj = "d0000000-0000-4000-8000-0000000000d2"
	visOld = "d0000000-0000-4000-8000-0000000000d3"
	visWai = "d0000000-0000-4000-8000-0000000000d4"
	visBob = "d0000000-0000-4000-8000-0000000000bb"
)

var (
	doctor  = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000001", FacilityID: facA, Role: "doctor"}
	doctor2 = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000002", FacilityID: facA, Role: "doctor"}
	nurse   = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000003", FacilityID: facA, Role: "nurse"}
	admin   = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000004", FacilityID: facA, Role: "admin"}
	staff   = authctx.Principal{UserID: "10000000-0000-4000-8000-000000000005", FacilityID: facA, Role: "staff"}
	doctorB = authctx.Principal{UserID: "10000000-0000-4000-8000-0000000000b1", FacilityID: facB, Role: "doctor"}
)

type env struct {
	svc      *service.Service
	store    *labstest.Store
	visits   *labstest.Visits
	billing  *labstest.Billing
	notifier *labstest.Notifier
	au       *audit.Memory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st := labstest.NewStore(
		domain.Test{Code: "CBC", Name: "Complete blood count", Sample: "blood", TATMinutes: 120, BPJSCovered: true, PriceIDR: 75000,
			Analytes: []domain.Analyte{{Code: "HGB", Name: "Hemoglobin", Unit: "g/dL", RefLow: 11, RefHigh: 14}}},
		domain.Test{Code: "CRP", Name: "CRP", Label: "C-reactive protein (CRP)", Sample: "blood", TATMinutes: 180, BPJSCovered: true, PriceIDR: 90000},
		domain.Test{Code: "GLUCOSE", Name: "Blood glucose", Sample: "blood", TATMinutes: 60, FastingRequired: true, PriceIDR: 35000},
	)
	st.People[doctor.UserID] = "dr. Anindya"
	st.People[patKen] = "Salsabila"
	visits, patients := labstest.NewVisits(), labstest.NewPatients()
	patients.Add(facA, patKen, "private")
	patients.Add(facA, patBpj, "bpjs")
	patients.Add(facB, patBob, "private")
	visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: doctor.UserID, Status: "in_room"})
	visits.Add(facA, domain.VisitRef{ID: visBpj, PatientID: patBpj, DoctorID: doctor.UserID, Status: "in_room"})
	visits.Add(facA, domain.VisitRef{ID: visOld, PatientID: patKen, DoctorID: doctor.UserID, Status: "done"})
	visits.Add(facA, domain.VisitRef{ID: visWai, PatientID: patKen, DoctorID: doctor.UserID, Status: "waiting"})
	visits.Add(facB, domain.VisitRef{ID: visBob, PatientID: patBob, DoctorID: doctorB.UserID, Status: "in_room"})
	e := &env{store: st, visits: visits, billing: &labstest.Billing{}, notifier: &labstest.Notifier{}, au: &audit.Memory{}}
	e.svc = service.New(st, e.au, visits, patients, service.WithBilling(e.billing), service.WithNotifier(e.notifier),
		service.WithClock(func() time.Time { return time.Date(2026, 12, 2, 3, 12, 0, 0, time.UTC) }))
	return e
}

func internalOrder() domain.OrderInput {
	return domain.OrderInput{PatientID: patKen, VisitID: visKen, Tests: []string{"CBC", "CRP"}, Priority: "routine", Destination: "internal",
		WaitForVisit: true, Reason: "Mild anemia suspected"}
}

func fields(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want validation error, got %v", err)
	}
	return ve.Fields
}

func lastAudit(e *env) audit.Entry { return e.au.Entries[len(e.au.Entries)-1] }

func TestInternalWaitingOrderHoldsAndCancelReleasesVisit(t *testing.T) {
	e := newEnv(t)
	c, err := e.svc.CreateOrder(t.Context(), doctor, internalOrder())
	if err != nil {
		t.Fatal(err)
	}
	o := c.Order
	if o.OrderNumber != "ORD-26-000001" || o.Status != "open" || !o.WaitForVisit || len(c.Warnings) != 0 || len(o.Items) != 2 {
		t.Fatalf("order: %+v %v", o, c.Warnings)
	}
	if o.Items[0].Accession != "LAB-26-000001" || o.Items[1].Accession != "LAB-26-000002" || o.Items[0].Status != "waiting_for_sample" || o.Items[0].BPJSCovered {
		t.Errorf("items: %+v", o.Items)
	}
	if got := e.visits.Status(visKen); got != "at_lab" {
		t.Fatalf("visit %s, want at_lab", got)
	}
	if lines := e.billing.Lines[o.ID]; len(lines) != 2 || lines[0].TestCode != "CBC" || lines[0].PriceIDR != 75000 {
		t.Errorf("bill lines: %+v", lines)
	}
	if a := lastAudit(e); a.Action != "lab.order.create" || a.ResourceID != o.ID || a.PatientID != patKen || a.FacilityID != facA || a.ActorID != doctor.UserID {
		t.Errorf("audit: %+v", a)
	} else if _, leaked := a.Metadata["reason"]; leaked || !slices.Equal(a.Metadata["tests"].([]string), []string{"CBC", "CRP"}) {
		t.Errorf("audit metadata: %v", a.Metadata)
	}

	// Another doctor cannot cancel it; the ordering doctor can; the visit returns to the room and the bill is voided.
	if _, err := e.svc.CancelOrder(t.Context(), doctor2, o.ID, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("other doctor: %v", err)
	}
	got, err := e.svc.CancelOrder(t.Context(), doctor, o.ID, "Ordered for the wrong patient")
	if err != nil || got.Status != "cancelled" || got.WaitForVisit {
		t.Fatalf("cancel: %+v %v", got, err)
	}
	if st := e.visits.Status(visKen); st != "in_room" {
		t.Errorf("visit %s, want in_room", st)
	}
	if !slices.Equal(e.billing.Voided, []string{o.ID}) {
		t.Errorf("voided: %v", e.billing.Voided)
	}
	if a := lastAudit(e); a.Action != "lab.order.cancel" || a.ResourceID != o.ID {
		t.Errorf("audit: %+v", a)
	}
	// Cancelling again changes nothing.
	n := len(e.au.Entries)
	if again, err := e.svc.CancelOrder(t.Context(), admin, o.ID, ""); err != nil || again.Status != "cancelled" || len(e.au.Entries) != n || len(e.billing.Voided) != 1 {
		t.Errorf("repeat cancel: %+v %v", again, err)
	}
}

func TestCancelKeepsVisitHeldByAnotherOrder(t *testing.T) {
	e := newEnv(t)
	first, err := e.svc.CreateOrder(t.Context(), doctor, internalOrder())
	if err != nil {
		t.Fatal(err)
	}
	// The visit is at_lab now, so a second order cannot hold it again (it is not in the room).
	in := internalOrder()
	in.Tests = []string{"GLUCOSE"}
	second, err := e.svc.CreateOrder(t.Context(), doctor, in)
	if err != nil || second.Order.WaitForVisit || !slices.Equal(second.Warnings, []string{"visit_not_in_room"}) {
		t.Fatalf("second: %+v %v", second, err)
	}
	// Cancelling the order that does not hold the visit leaves it at the lab.
	if _, err := e.svc.CancelOrder(t.Context(), doctor, second.Order.ID, ""); err != nil {
		t.Fatal(err)
	}
	if st := e.visits.Status(visKen); st != "at_lab" {
		t.Errorf("visit %s, want at_lab", st)
	}
	if _, err := e.svc.CancelOrder(t.Context(), doctor, first.Order.ID, ""); err != nil {
		t.Fatal(err)
	}
	if st := e.visits.Status(visKen); st != "in_room" {
		t.Errorf("visit %s, want in_room", st)
	}
}

func TestWaitNotHonoured(t *testing.T) {
	tests := []struct {
		name     string
		edit     func(*domain.OrderInput)
		warnings []string
		status   string
	}{
		{"visit not in room", func(in *domain.OrderInput) { in.VisitID = visWai; in.WaitForVisit = true }, []string{"visit_not_in_room"}, "waiting"},
		{"no visit", func(in *domain.OrderInput) { in.VisitID = "" }, []string{"visit_not_in_room"}, ""},
		{"not requested", func(in *domain.OrderInput) { in.WaitForVisit = false }, []string{}, "in_room"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			in := internalOrder()
			tt.edit(&in)
			c, err := e.svc.CreateOrder(t.Context(), doctor, in)
			if err != nil {
				t.Fatal(err)
			}
			if c.Order.WaitForVisit || !slices.Equal(c.Warnings, tt.warnings) {
				t.Errorf("wait %v warnings %v", c.Order.WaitForVisit, c.Warnings)
			}
			if in.VisitID != "" && e.visits.Status(in.VisitID) != tt.status {
				t.Errorf("visit %s, want %s", e.visits.Status(in.VisitID), tt.status)
			}
		})
	}
}

func TestExternalOrderNeverTouchesVisitOrBill(t *testing.T) {
	e := newEnv(t)
	in := internalOrder()
	in.Destination, in.ExternalLabName = "external", "Prodia"
	c, err := e.svc.CreateOrder(t.Context(), doctor, in)
	if err != nil {
		t.Fatal(err)
	}
	if c.Order.WaitForVisit || len(c.Warnings) != 0 || c.Order.ExternalLabName != "Prodia" || c.Order.Items[0].Status != "sent_external" || c.Order.Items[0].BPJSCovered {
		t.Fatalf("order: %+v %v", c.Order, c.Warnings)
	}
	if e.visits.Status(visKen) != "in_room" || len(e.visits.Calls) != 0 || len(e.billing.Lines) != 0 {
		t.Errorf("visit %s calls %v lines %v", e.visits.Status(visKen), e.visits.Calls, e.billing.Lines)
	}
	if _, err := e.svc.CancelOrder(t.Context(), doctor, c.Order.ID, ""); err != nil || len(e.billing.Voided) != 0 || len(e.visits.Calls) != 0 {
		t.Errorf("cancel: %v voided %v calls %v", err, e.billing.Voided, e.visits.Calls)
	}
}

func TestBPJSCoverageAndFasting(t *testing.T) {
	e := newEnv(t)
	in := internalOrder()
	in.PatientID, in.VisitID, in.Tests = patBpj, visBpj, []string{"CBC", "GLUCOSE"}
	c, err := e.svc.CreateOrder(t.Context(), doctor, in)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Order.Items[0].BPJSCovered || c.Order.Items[1].BPJSCovered || !c.Order.FastingRequired() {
		t.Errorf("items %+v", c.Order.Items)
	}
	if l := e.billing.Lines[c.Order.ID]; !l[0].BPJSCovered || l[1].BPJSCovered {
		t.Errorf("lines %+v", l)
	}
}

func TestUrgentNotifies(t *testing.T) {
	e := newEnv(t)
	in := internalOrder()
	in.Priority = "urgent"
	c, err := e.svc.CreateOrder(t.Context(), doctor, in)
	if err != nil || !slices.Equal(e.notifier.Urgent, []string{c.Order.ID}) {
		t.Fatalf("%v %v", err, e.notifier.Urgent)
	}
	e2 := newEnv(t)
	if _, err := e2.svc.CreateOrder(t.Context(), doctor, internalOrder()); err != nil || len(e2.notifier.Urgent) != 0 {
		t.Errorf("routine order notified: %v", e2.notifier.Urgent)
	}
}

func TestBillingFailureUndoesOrderAndVisit(t *testing.T) {
	e := newEnv(t)
	e.billing.Err = errors.New("billing down")
	if _, err := e.svc.CreateOrder(t.Context(), doctor, internalOrder()); err == nil {
		t.Fatal("want error")
	}
	if st := e.visits.Status(visKen); st != "in_room" {
		t.Errorf("visit %s", st)
	}
	page, err := e.svc.ListOrders(t.Context(), doctor, domain.OrderFilter{Status: "open"})
	if err != nil || len(page.Orders) != 0 {
		t.Errorf("open orders after failure: %v %v", page.Orders, err)
	}
}

func TestValidation(t *testing.T) {
	tests := []struct {
		name string
		edit func(*domain.OrderInput)
		want map[string]string
	}{
		{"no tests", func(in *domain.OrderInput) { in.Tests = nil }, map[string]string{"tests": "add at least one test"}},
		{"unknown and duplicate", func(in *domain.OrderInput) { in.Tests = []string{"CBC", "XYZ", "CBC"} },
			map[string]string{"tests[1]": "unknown test code XYZ", "tests[2]": "duplicate test CBC"}},
		{"too many", func(in *domain.OrderInput) { in.Tests = make([]string, 21) }, map[string]string{"tests": "at most 20 tests per order"}},
		{"external needs a lab", func(in *domain.OrderInput) { in.Destination = "external" }, map[string]string{"external_lab_name": "required for an outside lab"}},
		{"patient required", func(in *domain.OrderInput) { in.PatientID = "" }, map[string]string{"patient_id": "required"}},
		{"bad enums", func(in *domain.OrderInput) { in.Priority, in.Destination = "x", "y" },
			map[string]string{"priority": "must be routine or urgent", "destination": "must be internal or external"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			in := internalOrder()
			tt.edit(&in)
			_, err := e.svc.CreateOrder(t.Context(), doctor, in)
			got := fields(t, err)
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s: %q, want %q (all %v)", k, got[k], v, got)
				}
			}
		})
	}
}

func TestRolesAndFacilityIsolation(t *testing.T) {
	e := newEnv(t)
	for _, who := range []authctx.Principal{nurse, admin, staff, {UserID: doctor.UserID, Role: "doctor"}} {
		if _, err := e.svc.CreateOrder(t.Context(), who, internalOrder()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s create: %v", who.Role, err)
		}
	}
	c, err := e.svc.CreateOrder(t.Context(), doctor, domain.OrderInput{PatientID: patKen, Tests: []string{"CRP"}, Priority: "routine", Destination: "internal"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ListOrders(t.Context(), staff, domain.OrderFilter{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff list: %v", err)
	}
	for _, who := range []authctx.Principal{doctor, nurse, admin} {
		if _, err := e.svc.ListOrders(t.Context(), who, domain.OrderFilter{}); err != nil {
			t.Errorf("%s list: %v", who.Role, err)
		}
	}
	for _, who := range []authctx.Principal{doctor, nurse, admin, staff} {
		if _, err := e.svc.GetOrder(t.Context(), who, c.Order.ID); err != nil {
			t.Errorf("%s get: %v", who.Role, err)
		}
	}
	for _, who := range []authctx.Principal{nurse, staff} {
		if _, err := e.svc.CancelOrder(t.Context(), who, c.Order.ID, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s cancel: %v", who.Role, err)
		}
	}
	if _, err := e.svc.Catalog(t.Context(), authctx.Principal{Role: "doctor"}, "", 0); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility catalog: %v", err)
	}

	// Facility B sees none of facility A's rows, and A's ids are 404 as inputs.
	if _, err := e.svc.GetOrder(t.Context(), doctorB, c.Order.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B reads A's order: %v", err)
	}
	if _, err := e.svc.CancelOrder(t.Context(), doctorB, c.Order.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B cancels A's order: %v", err)
	}
	if page, _ := e.svc.ListOrders(t.Context(), doctorB, domain.OrderFilter{}); len(page.Orders) != 0 {
		t.Errorf("B lists A's orders: %v", page.Orders)
	}
	for name, in := range map[string]domain.OrderInput{
		"patient of A":       {PatientID: patKen, Tests: []string{"CBC"}, Priority: "routine", Destination: "internal"},
		"visit of A":         {PatientID: patBob, VisitID: visKen, Tests: []string{"CBC"}, Priority: "routine", Destination: "internal"},
		"unknown patient id": {PatientID: "c0000000-0000-4000-8000-0000000000ff", Tests: []string{"CBC"}, Priority: "routine", Destination: "internal"},
	} {
		if _, err := e.svc.CreateOrder(t.Context(), doctorB, in); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVisitRules(t *testing.T) {
	e := newEnv(t)
	in := internalOrder()
	in.VisitID = visOld
	if _, err := e.svc.CreateOrder(t.Context(), doctor, in); !errors.Is(err, domain.ErrVisitClosed) {
		t.Errorf("closed visit: %v", err)
	}
	in.VisitID = visBpj // another patient's visit
	if got := fields(t, func() error { _, err := e.svc.CreateOrder(t.Context(), doctor, in); return err }()); got["visit_id"] == "" {
		t.Errorf("visit of another patient: %v", got)
	}
	// A colleague's visit is not held: the order is placed without the wait.
	in = internalOrder()
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: doctor2.UserID, Status: "in_room"})
	c, err := e.svc.CreateOrder(t.Context(), doctor, in)
	if err != nil || c.Order.WaitForVisit || e.visits.Status(visKen) != "in_room" {
		t.Errorf("colleague's visit: %+v %v", c, err)
	}
}

func TestListFiltersPagingAndAudit(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if _, err := e.svc.CreateOrder(t.Context(), doctor, domain.OrderInput{PatientID: patKen, Tests: []string{"CBC"}, Priority: "routine", Destination: "internal"}); err != nil {
			t.Fatal(err)
		}
	}
	ext, err := e.svc.CreateOrder(t.Context(), doctor, domain.OrderInput{PatientID: patBpj, Tests: []string{"CBC"}, Priority: "urgent", Destination: "external", ExternalLabName: "Prodia"})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := e.svc.ListOrders(t.Context(), nurse, domain.OrderFilter{Limit: 2})
	if err != nil || len(p1.Orders) != 2 || p1.Next == nil {
		t.Fatalf("page 1: %v %v", p1, err)
	}
	p2, err := e.svc.ListOrders(t.Context(), nurse, domain.OrderFilter{Limit: 2, Cursor: p1.Next})
	if err != nil || len(p2.Orders) != 2 || p2.Next != nil || p1.Orders[0].ID == p2.Orders[0].ID {
		t.Fatalf("page 2: %v %v", p2, err)
	}
	if got, _ := e.svc.ListOrders(t.Context(), doctor, domain.OrderFilter{Destination: "external"}); len(got.Orders) != 1 || got.Orders[0].ID != ext.Order.ID {
		t.Errorf("destination filter: %v", got.Orders)
	}
	if got, _ := e.svc.ListOrders(t.Context(), doctor, domain.OrderFilter{PatientID: patKen}); len(got.Orders) != 3 {
		t.Errorf("patient filter: %v", got.Orders)
	}
	if a := lastAudit(e); a.Action != "lab.order.list" || a.PatientID != patKen {
		t.Errorf("audit: %+v", a)
	}
	for _, f := range []domain.OrderFilter{{Status: "x"}, {Destination: "x"}, {From: "2026-13-01"}, {PatientID: "nope"}, {From: "2026-12-05", To: "2026-12-01"}, {Limit: 101}, {Limit: -1}} {
		if _, err := e.svc.ListOrders(t.Context(), doctor, f); err == nil {
			t.Errorf("filter %+v accepted", f)
		}
	}
	if _, err := e.svc.GetOrder(t.Context(), doctor, ext.Order.ID); err != nil || lastAudit(e).Action != "lab.order.read" {
		t.Errorf("get audit: %v %+v", err, lastAudit(e))
	}
}

func TestCancelWithResultsRefused(t *testing.T) {
	e := newEnv(t)
	c, _ := e.svc.CreateOrder(t.Context(), doctor, internalOrder())
	// Simulate #21 entering a result: the fake store flags it through the order status.
	e.store.MarkResulted(c.Order.ID)
	if _, err := e.svc.CancelOrder(t.Context(), doctor, c.Order.ID, ""); !errors.Is(err, domain.ErrOrderHasResults) {
		t.Errorf("cancel with results: %v", err)
	}
}

func TestCatalogDestinationsAndCounts(t *testing.T) {
	e := newEnv(t)
	tests, err := e.svc.Catalog(t.Context(), staff, "c-reactive", 0)
	if err != nil || len(tests) != 1 || tests[0].Code != "CRP" {
		t.Fatalf("search: %v %v", tests, err)
	}
	e.store.Hidden[facA+"|CBC"] = true
	if all, _ := e.svc.Catalog(t.Context(), nurse, "", 0); len(all) != 2 {
		t.Errorf("hidden test listed: %v", all)
	}
	if _, err := e.svc.CreateOrder(t.Context(), doctor, internalOrder()); fields(t, err)["tests[0]"] != "unknown test code CBC" {
		t.Errorf("hidden test ordered: %v", err)
	}

	if _, err := e.svc.AddDestination(t.Context(), doctor, "Lab Medika"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("doctor adds destination: %v", err)
	}
	if _, err := e.svc.AddDestination(t.Context(), admin, " "); fields(t, err)["name"] != "required" {
		t.Errorf("blank name: %v", err)
	}
	if _, err := e.svc.AddDestination(t.Context(), admin, "Lab Medika Kemang"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddDestination(t.Context(), admin, "lab medika kemang"); !errors.Is(err, domain.ErrNameTaken) {
		t.Errorf("duplicate: %v", err)
	}
	ds, _ := e.svc.Destinations(t.Context(), staff)
	if len(ds) != 4 || ds[0].ID != "global:prodia" || ds[3].Scope != "facility" {
		t.Errorf("destinations: %v", ds)
	}

	c, _ := e.svc.CreateOrder(t.Context(), doctor, domain.OrderInput{PatientID: patKen, VisitID: visKen, Tests: []string{"CRP"}, Priority: "routine", Destination: "internal"})
	counts, _ := e.svc.VisitCounts(t.Context(), facA, []string{visKen, visBpj})
	if counts[visKen] != (domain.VisitCount{Pending: 1, Total: 1}) || len(counts) != 1 {
		t.Errorf("counts: %v", counts)
	}
	if ids, _ := e.svc.OrderIDsForVisit(t.Context(), facA, visKen); !slices.Equal(ids, []string{c.Order.ID}) {
		t.Errorf("ids: %v", ids)
	}
	if ids, _ := e.svc.OrderIDsForVisit(t.Context(), facB, visKen); len(ids) != 0 {
		t.Errorf("other facility ids: %v", ids)
	}
}
