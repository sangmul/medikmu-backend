package service_test

import (
	"sync"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/labs/service"
)

// TestParallelEntriesOfTheLastTwoHeldResults: two nurses enter the last two held results of a visit at the same time.
// The visit must come back exactly once, whoever is last.
func TestParallelEntriesOfTheLastTwoHeldResults(t *testing.T) {
	for range 20 {
		e := newResultsEnv(t)
		_, a := e.held(t, "CRP")
		e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: doctor.UserID, Status: "in_room"})
		_, b := e.held(t, "DENGUE_NS1")
		if e.visits.Status(visKen) != "at_lab" {
			t.Fatal("not held")
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, entry := range []struct {
			id string
			in service.EntryInput
		}{{a["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}}, {b["DENGUE_NS1"], service.EntryInput{Assessment: "normal"}}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = e.svc.EnterResult(t.Context(), nurse, entry.id, entry.in)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("entry %d: %v", i, err)
			}
		}
		backs := 0
		for _, c := range e.visits.Calls {
			if c == "back:"+visKen {
				backs++
			}
		}
		if e.visits.Status(visKen) != "back_from_lab" || backs != 1 {
			t.Fatalf("visit %s after %d moves: %v", e.visits.Status(visKen), backs, e.visits.Calls)
		}
	}
}
