package service_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

func teeth(kv ...string) map[string]domain.Tooth {
	m := map[string]domain.Tooth{}
	for i := 0; i+3 <= len(kv); i += 3 {
		m[kv[i]] = domain.Tooth{Condition: kv[i+1], Note: kv[i+2]}
	}
	return m
}

func TestOdontogramEmptyThenSave(t *testing.T) {
	e := newNotesEnv(t)
	o, err := e.svc.Odontogram(t.Context(), doctor, patKen)
	if err != nil || o.Revision != 0 || len(o.Teeth) != 0 || o.UpdatedAt != nil || o.UpdatedBy != nil || o.PatientID != patKen {
		t.Fatalf("empty chart: %+v %v", o, err)
	}
	*e.clock = now.Add(time.Hour)
	saved, err := e.svc.SaveOdontogram(t.Context(), doctor, patKen, service.OdontogramInput{BaseRevision: 0, VisitID: visKen,
		Teeth: teeth("18", "missing", "Extracted 2019", "24", "cavity", "Dentin caries", "26", "healthy", "ok")})
	if err != nil || saved.Revision != 1 || len(saved.Teeth) != 2 || saved.Teeth["18"].Note != "Extracted 2019" || saved.UpdatedBy.ID != doctor.UserID ||
		!saved.UpdatedAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("saved: %+v %v", saved, err)
	}
	if _, ok := saved.Teeth["26"]; ok {
		t.Error("a healthy tooth was stored")
	}
	got, _ := e.svc.Odontogram(t.Context(), doctor2, patKen)
	if got.Revision != 1 || len(got.Teeth) != 2 {
		t.Errorf("another doctor sees: %+v", got)
	}
	acts := e.au.Actions()
	if !slices.Equal(acts, []string{"odontogram.read", "odontogram.update", "odontogram.read"}) {
		t.Fatalf("audit: %v", acts)
	}
	for _, en := range e.au.Entries {
		if en.PatientID != patKen || en.FacilityID != facA {
			t.Errorf("audit entry: %+v", en)
		}
		for k, v := range en.Metadata {
			if s, _ := v.(string); strings.Contains(s, "caries") || strings.Contains(k, "teeth") || strings.Contains(k, "note") {
				t.Errorf("audit leaks the chart: %s=%v", k, v)
			}
		}
	}
}

func TestOdontogramOptimisticConcurrency(t *testing.T) {
	e := newNotesEnv(t)
	save := func(who authctx.Principal, base int, t_ map[string]domain.Tooth) (domain.Odontogram, error) {
		return e.svc.SaveOdontogram(t.Context(), who, patKen, service.OdontogramInput{BaseRevision: base, Teeth: t_})
	}
	for i := 0; i < 5; i++ { // revisions 1..5
		if _, err := save(doctor, i, teeth("24", "cavity", "")); err != nil {
			t.Fatal(err)
		}
	}
	// two tabs both loaded revision 5: the first saves, the second is told the current revision
	if o, err := save(doctor, 5, teeth("24", "filling", "Composite")); err != nil || o.Revision != 6 {
		t.Fatalf("first save: %+v %v", o, err)
	}
	_, err := save(doctor2, 5, teeth("26", "cavity", ""))
	var rc *domain.RevisionConflictError
	if !errors.As(err, &rc) || rc.Current != 6 {
		t.Fatalf("stale save: %v", err)
	}
	if _, err := save(doctor2, 7, nil); !errors.As(err, &rc) || rc.Current != 6 {
		t.Fatalf("future base: %v", err)
	}
	if cur, _ := e.svc.Odontogram(t.Context(), doctor, patKen); cur.Revision != 6 || cur.Teeth["24"].Condition != "filling" || len(cur.Teeth) != 1 {
		t.Fatalf("the lost save changed the chart: %+v", cur)
	}

	t.Run("simultaneous saves of one base: exactly one wins", func(t *testing.T) {
		const n = 20
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = e.svc.SaveOdontogram(t.Context(), doctor, patKen, service.OdontogramInput{BaseRevision: 6, Teeth: teeth("38", "planned", "")})
			}()
		}
		wg.Wait()
		wins := 0
		for _, err := range errs {
			if err == nil {
				wins++
			} else if !errors.As(err, &rc) {
				t.Fatalf("unexpected: %v", err)
			}
		}
		if cur, _ := e.svc.Odontogram(t.Context(), doctor, patKen); wins != 1 || cur.Revision != 7 {
			t.Fatalf("wins=%d revision=%d", wins, cur.Revision)
		}
	})
}

func TestOdontogramValidation(t *testing.T) {
	e := newNotesEnv(t)
	for _, c := range []struct {
		name string
		in   service.OdontogramInput
		want []string
	}{
		{"bad tooth", service.OdontogramInput{Teeth: teeth("19", "cavity", "")}, []string{"teeth.19"}},
		{"bad condition", service.OdontogramInput{Teeth: teeth("24", "x", "")}, []string{"teeth.24.condition"}},
		{"both", service.OdontogramInput{Teeth: teeth("19", "cavity", "", "24", "x", "")}, []string{"teeth.19", "teeth.24.condition"}},
		{"long note", service.OdontogramInput{Teeth: teeth("24", "cavity", strings.Repeat("a", 201))}, []string{"teeth.24.note"}},
		{"negative base", service.OdontogramInput{BaseRevision: -1}, []string{"base_revision"}},
		{"visit not a uuid", service.OdontogramInput{VisitID: "x"}, []string{"visit_id"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := e.svc.SaveOdontogram(t.Context(), doctor, patKen, c.in)
			assertFields(t, err, c.want...)
		})
	}
	if _, err := e.svc.SaveOdontogram(t.Context(), doctor, patKen, service.OdontogramInput{VisitID: visBob}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("visit of another facility: %v", err)
	}
	if len(e.au.Entries) != 0 {
		t.Errorf("refused saves were audited: %v", e.au.Actions())
	}
	if cur, _ := e.svc.Odontogram(t.Context(), doctor, patKen); cur.Revision != 0 {
		t.Errorf("a refused save changed the chart: %+v", cur)
	}
}

func TestOdontogramRolesAndIsolation(t *testing.T) {
	e := newNotesEnv(t)
	for _, p := range []authctx.Principal{nurse, front, admin, {UserID: doctor.UserID, Role: "doctor"}} {
		if _, err := e.svc.Odontogram(t.Context(), p, patKen); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s read: %v", p.Role, err)
		}
		if _, err := e.svc.SaveOdontogram(t.Context(), p, patKen, service.OdontogramInput{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s save: %v", p.Role, err)
		}
		if _, err := e.svc.OdontogramRevisions(t.Context(), p, patKen, 0, nil); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s history: %v", p.Role, err)
		}
	}
	// a doctor of facility B never reaches facility A's patient, and the other way round
	if _, err := e.svc.Odontogram(t.Context(), doctorB, patKen); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B reads A: %v", err)
	}
	if _, err := e.svc.SaveOdontogram(t.Context(), doctorB, patKen, service.OdontogramInput{}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B saves A: %v", err)
	}
	if _, err := e.svc.OdontogramRevisions(t.Context(), doctorB, patKen, 0, nil); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B history A: %v", err)
	}
	if _, err := e.svc.Odontogram(t.Context(), doctor, patBob); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("A reads B: %v", err)
	}
	if _, err := e.svc.Odontogram(t.Context(), doctor, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}
	if len(e.au.Entries) != 0 {
		t.Errorf("refused requests were audited: %v", e.au.Actions())
	}
}

func TestOdontogramRevisionHistoryIsAppendOnly(t *testing.T) {
	e := newNotesEnv(t)
	steps := []map[string]domain.Tooth{
		teeth("18", "missing", "", "24", "cavity", ""),
		teeth("18", "missing", "", "24", "filling", "", "38", "planned", ""),
		teeth("24", "filling", "", "38", "planned", ""),
		teeth("24", "filling", "", "38", "planned", ""), // nothing changed
	}
	for i, st := range steps {
		*e.clock = now.Add(time.Duration(i) * time.Hour)
		in := service.OdontogramInput{BaseRevision: i, Teeth: st}
		if i == 1 {
			in.VisitID = visKen
		}
		if _, err := e.svc.SaveOdontogram(t.Context(), doctor, patKen, in); err != nil {
			t.Fatal(err)
		}
	}
	page, err := e.svc.OdontogramRevisions(t.Context(), doctor, patKen, 0, nil)
	if err != nil || len(page.Rows) != 4 || page.Next != nil {
		t.Fatalf("%+v %v", page, err)
	}
	byRev := map[int]domain.OdontogramRevision{}
	for _, r := range page.Rows {
		byRev[r.Revision] = r
	}
	for rev, ch := range map[int][]string{1: {"18", "24"}, 2: {"24", "38"}, 3: {"18"}, 4: {}} {
		got := byRev[rev]
		if !slices.Equal(got.ChangedTeeth, ch) || got.SavedBy.ID != doctor.UserID {
			t.Errorf("revision %d: %+v want changed %v", rev, got, ch)
		}
	}
	if page.Rows[0].Revision != 4 || page.Rows[3].Revision != 1 || byRev[2].VisitID != visKen || byRev[1].VisitID != "" {
		t.Errorf("order or visit: %+v", page.Rows)
	}

	// paging: two at a time, newest first, no row twice
	p1, _ := e.svc.OdontogramRevisions(t.Context(), doctor, patKen, 2, nil)
	p2, _ := e.svc.OdontogramRevisions(t.Context(), doctor, patKen, 2, p1.Next)
	if len(p1.Rows) != 2 || p1.Next == nil || len(p2.Rows) != 2 || p2.Next != nil || p1.Rows[0].Revision != 4 || p2.Rows[0].Revision != 2 || p2.Rows[1].Revision != 1 {
		t.Fatalf("paging: %+v %+v", p1, p2)
	}
	if _, err := e.svc.OdontogramRevisions(t.Context(), doctor, patKen, 101, nil); !errors.As(err, new(*domain.ValidationError)) {
		t.Errorf("limit: %v", err)
	}
}
