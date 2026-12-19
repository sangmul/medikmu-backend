package domain

import (
	"reflect"
	"testing"
	"time"
)

func TestPlanForms(t *testing.T) {
	kinds := map[string]string{"a": KindNarcotic, "b": KindPsychotropic, "c": KindNarcotic, "d": KindPsychotropic}
	got := PlanForms([]LineInput{{ProductID: "a"}, {ProductID: "b"}, {ProductID: "c"}, {ProductID: "d"}}, kinds)
	want := []FormPlan{{KindNarcotic, []string{"a"}, 3}, {KindNarcotic, []string{"c"}, 3}, {KindPsychotropic, []string{"b", "d"}, 2}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if len(PlanForms(nil, kinds)) != 0 {
		t.Error("no lines, no forms")
	}
}

func TestStageOf(t *testing.T) {
	for _, c := range []struct {
		status  string
		replied bool
		want    string
	}{{PODraft, false, "sign"}, {POSent, false, "send"}, {POSent, true, "check"}, {POPartly, false, "check"}, {POReceived, false, "delivered"}, {POClosed, true, "delivered"}} {
		if got := StageOf(c.status, c.replied); got != c.want {
			t.Errorf("%s/%v: %s", c.status, c.replied, got)
		}
	}
}

func TestSipnapDue(t *testing.T) {
	z := time.FixedZone("WIB", 7*3600)
	for _, c := range []struct{ today, want string }{{"2026-10-01", "2026-10-10"}, {"2026-10-10", "2026-10-10"}, {"2026-10-11", "2026-11-10"}, {"2026-10-21", "2026-11-10"}, {"2026-12-15", "2027-01-10"}} {
		d, _ := time.ParseInLocation("2006-01-02", c.today, z)
		if got := SipnapDue(d).Format("2006-01-02"); got != c.want {
			t.Errorf("%s: %s, want %s", c.today, got, c.want)
		}
	}
}
