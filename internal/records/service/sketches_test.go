package service_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

type sketchEnv struct {
	*notesEnv
	files *recordstest.Files
	next  int
}

func newSketchEnv(t *testing.T) *sketchEnv {
	t.Helper()
	e := &sketchEnv{notesEnv: newNotesEnv(t), files: recordstest.NewFiles()}
	e.store.AddUser(admin.UserID, "Admin")
	e.svc = service.New(e.store, e.au, e.visits, e.patient, service.WithDoctors(e.doctors), service.WithSketchFiles(e.files),
		service.WithClock(func() time.Time { return *e.clock }))
	return e
}

// image registers a ready PNG the user uploaded.
func (e *sketchEnv) image(owner authctx.Principal) string {
	e.next++
	id := fmt.Sprintf("f0000000-0000-4000-8000-%012d", e.next)
	e.files.Add(recordstest.FakeFile{ID: id, Owner: owner.UserID, Purpose: "sketch", ContentType: "image/png", SizeBytes: 150_000})
	return id
}

func (e *sketchEnv) input(owner authctx.Principal) service.SketchInput {
	return service.SketchInput{TemplateID: "face-front", Title: "Sketch: Face, front", ImageFileID: e.image(owner), Width: 920, Height: 690,
		Pins: []domain.Pin{{N: 1, X: 412, Y: 188, Color: "#c8451f", Title: "Papules", Note: "Papules, 14"}}}
}

func TestCreateSketch(t *testing.T) {
	e := newSketchEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "x"})
	in := e.input(doctor)
	in.VisitID, in.RecordID = visKen, rec.ID
	v, err := e.svc.CreateSketch(t.Context(), doctor, patKen, in)
	if err != nil {
		t.Fatal(err)
	}
	if v.PatientID != patKen || v.VisitID != visKen || v.RecordID != rec.ID || v.TemplateID != "face-front" || len(v.Pins) != 1 || v.CreatedBy.ID != doctor.UserID ||
		!strings.Contains(v.ImageURL, in.ImageFileID) || v.ImageURLExpiresAt.IsZero() || v.CreatedAt.IsZero() {
		t.Fatalf("sketch: %+v", v)
	}
	if e.files.AttachedTo(in.ImageFileID) != v.ID {
		t.Error("the image was not claimed by the sketch")
	}
	if got := e.au.Actions(); got[len(got)-1] != "sketch.create" {
		t.Fatalf("audit: %v", got)
	}
	last := e.au.Entries[len(e.au.Entries)-1]
	if last.PatientID != patKen || last.ResourceID != v.ID || last.FacilityID != facA || last.ActorID != doctor.UserID {
		t.Errorf("audit entry: %+v", last)
	}
	for k, val := range last.Metadata {
		if s, _ := val.(string); strings.Contains(s, "Papules") || k == "title" || k == "pins" {
			t.Errorf("audit leaks sketch content: %s=%v", k, val)
		}
	}

	t.Run("record alone gives the visit", func(t *testing.T) {
		in := e.input(doctor)
		in.RecordID = rec.ID
		v, err := e.svc.CreateSketch(t.Context(), doctor, patKen, in)
		if err != nil || v.VisitID != visKen {
			t.Fatalf("%+v %v", v, err)
		}
	})
	t.Run("draft sketch without visit or record", func(t *testing.T) {
		v, err := e.svc.CreateSketch(t.Context(), doctor, patKen, e.input(doctor))
		if err != nil || v.VisitID != "" || v.RecordID != "" {
			t.Fatalf("%+v %v", v, err)
		}
	})
	t.Run("the image cannot be used twice", func(t *testing.T) {
		_, err := e.svc.CreateSketch(t.Context(), doctor, patKen, in)
		assertFields(t, err, "image_file_id")
	})
}

func assertFields(t *testing.T, err error, want ...string) {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want a validation error, got %v", err)
	}
	if len(ve.Fields) != len(want) {
		t.Fatalf("fields %v, want %v", ve.Fields, want)
	}
	for _, f := range want {
		if ve.Fields[f] == "" {
			t.Fatalf("fields %v, want %s", ve.Fields, f)
		}
	}
}

func TestCreateSketchRulesAndIsolation(t *testing.T) {
	e := newSketchEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "x"})
	signed := e.create(t, doctor, visKen2, map[string]string{"cc": "y"})
	if _, err := e.svc.SignRecord(t.Context(), doctor, signed.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	bobRec, err := e.store.CreateRecord(t.Context(), facB, domain.NoteInput{PatientID: patBob, DoctorID: doctorB.UserID, Specialty: "pediatrics"}, now)
	if err != nil {
		t.Fatal(err)
	}

	badFile := func(mod func(*recordstest.FakeFile)) string {
		e.next++
		f := recordstest.FakeFile{ID: fmt.Sprintf("f0000000-0000-4000-8000-%012d", e.next), Owner: doctor.UserID, Purpose: "sketch", ContentType: "image/png", SizeBytes: 100}
		mod(&f)
		e.files.Add(f)
		return f.ID
	}
	big := badFile(func(f *recordstest.FakeFile) { f.SizeBytes = 2<<20 + 1 })
	exact := badFile(func(f *recordstest.FakeFile) { f.SizeBytes = 2 << 20 })
	pdf := badFile(func(f *recordstest.FakeFile) { f.ContentType = "application/pdf" })
	webp := badFile(func(f *recordstest.FakeFile) { f.ContentType = "image/webp" })
	jpeg := badFile(func(f *recordstest.FakeFile) { f.ContentType = "image/jpeg" })
	param := badFile(func(f *recordstest.FakeFile) { f.ContentType = "image/png; charset=binary" })
	otherPurpose := badFile(func(f *recordstest.FakeFile) { f.Purpose = "avatar" })
	others := badFile(func(f *recordstest.FakeFile) { f.Owner = doctor2.UserID })
	taken := badFile(func(f *recordstest.FakeFile) { f.AttachedTo = "something" })

	tooManyPins := make([]domain.Pin, 51)
	for i := range tooManyPins {
		tooManyPins[i] = domain.Pin{N: i + 1, Color: "#000000"}
	}
	for _, c := range []struct {
		name    string
		who     authctx.Principal
		patient string
		mod     func(*service.SketchInput)
		err     error    // sentinel
		fields  []string // validation fields
	}{
		{"nurse", nurse, patKen, nil, domain.ErrForbidden, nil},
		{"front desk", front, patKen, nil, domain.ErrForbidden, nil},
		{"admin", admin, patKen, nil, domain.ErrForbidden, nil},
		{"no facility", authctx.Principal{UserID: doctor.UserID, Role: "doctor"}, patKen, nil, domain.ErrForbidden, nil},
		{"patient of another facility", doctor, patBob, nil, domain.ErrNotFound, nil},
		{"doctor of another facility", doctorB, patKen, nil, domain.ErrNotFound, nil},
		{"unknown template", doctor, patKen, func(in *service.SketchInput) { in.TemplateID = "face" }, nil, []string{"template_id"}},
		{"blank title", doctor, patKen, func(in *service.SketchInput) { in.Title = "  " }, nil, []string{"title"}},
		{"51 pins", doctor, patKen, func(in *service.SketchInput) { in.Pins = tooManyPins }, nil, []string{"pins"}},
		{"pin outside the image", doctor, patKen, func(in *service.SketchInput) { in.Pins[0].X = 921 }, nil, []string{"pins.0.x"}},
		{"zero width", doctor, patKen, func(in *service.SketchInput) { in.Width = 0 }, nil, []string{"width"}},
		{"image id not a uuid", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = "x" }, nil, []string{"image_file_id"}},
		{"unknown image", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = "f9999999-0000-4000-8000-000000000000" }, nil, []string{"image_file_id"}},
		{"image over 2 MB", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = big }, nil, []string{"image_file_id"}},
		{"image of exactly 2 MB", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = exact }, nil, nil},
		{"pdf", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = pdf }, nil, []string{"image_file_id"}},
		{"webp", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = webp }, nil, []string{"image_file_id"}},
		{"jpeg", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = jpeg }, nil, nil},
		{"png with parameters", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = param }, nil, nil},
		{"file of another purpose", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = otherPurpose }, nil, []string{"image_file_id"}},
		{"file of another user", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = others }, nil, []string{"image_file_id"}},
		{"file already attached", doctor, patKen, func(in *service.SketchInput) { in.ImageFileID = taken }, nil, []string{"image_file_id"}},
		{"visit of another facility", doctor, patKen, func(in *service.SketchInput) { in.VisitID = visBob }, domain.ErrNotFound, nil},
		{"unknown visit", doctor, patKen, func(in *service.SketchInput) { in.VisitID = visNoPat }, domain.ErrNotFound, nil},
		{"record of another facility", doctor, patKen, func(in *service.SketchInput) { in.RecordID = bobRec.ID }, domain.ErrNotFound, nil},
		{"unknown record", doctor, patKen, func(in *service.SketchInput) { in.RecordID = "e9999999-0000-4000-8000-000000000000" }, domain.ErrNotFound, nil},
		{"signed record", doctor, patKen, func(in *service.SketchInput) { in.RecordID = signed.ID }, domain.ErrRecordSigned, nil},
		{"record of another visit", doctor, patKen, func(in *service.SketchInput) { in.RecordID, in.VisitID = rec.ID, visKen2 }, nil, []string{"record_id"}},
		{"record of the visit", doctor, patKen, func(in *service.SketchInput) { in.RecordID, in.VisitID = rec.ID, visKen }, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			audits := len(e.au.Entries)
			in := e.input(doctor)
			if c.mod != nil {
				c.mod(&in)
			}
			_, err := e.svc.CreateSketch(t.Context(), c.who, c.patient, in)
			switch {
			case c.err != nil:
				if !errors.Is(err, c.err) {
					t.Fatalf("got %v want %v", err, c.err)
				}
			case c.fields != nil:
				assertFields(t, err, c.fields...)
			case err != nil:
				t.Fatalf("unexpected: %v", err)
			}
			if (c.err != nil || c.fields != nil) && len(e.au.Entries) != audits {
				t.Error("a refused request must not write an audit row")
			}
		})
	}
	if left := e.files.AttachedTo(taken); left != "something" {
		t.Errorf("an attached file was touched: %q", left)
	}
}

func TestCreateSketchAttachRaceDiscardsTheRow(t *testing.T) {
	e := newSketchEnv(t)
	e.files.AttachErr = domain.ErrNotFound // somebody claimed the image between the check and the claim
	in := e.input(doctor)
	_, err := e.svc.CreateSketch(t.Context(), doctor, patKen, in)
	assertFields(t, err, "image_file_id")
	e.files.AttachErr = nil
	page, err := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{})
	if err != nil || len(page.Rows) != 0 {
		t.Fatalf("the orphan sketch is visible: %+v %v", page, err)
	}
	for _, a := range e.au.Actions() {
		if a == "sketch.create" {
			t.Error("a discarded sketch must not be audited as created")
		}
	}
	e.files.AttachErr = errors.New("storage down")
	if _, err := e.svc.CreateSketch(t.Context(), doctor, patKen, e.input(doctor)); err == nil || errors.As(err, new(*domain.ValidationError)) {
		t.Errorf("an infrastructure error must stay an error: %v", err)
	}
}

func TestSketchesNeedTheFilesModule(t *testing.T) {
	e := newNotesEnv(t) // no WithSketchFiles
	_, err := e.svc.CreateSketch(t.Context(), doctor, patKen, service.SketchInput{})
	if !errors.Is(err, domain.ErrFilesUnavailable) {
		t.Fatalf("got %v", err)
	}
	if _, err := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{}); !errors.Is(err, domain.ErrFilesUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestSketchReadListAndRemove(t *testing.T) {
	e := newSketchEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "x"})
	var ids []string
	for i, tpl := range []string{"face-front", "face-front", "body", "face-front"} {
		*e.clock = now.Add(time.Duration(i) * time.Minute)
		in := e.input(doctor)
		in.TemplateID = tpl
		if i == 1 {
			in.VisitID, in.RecordID = visKen, rec.ID
		}
		v, err := e.svc.CreateSketch(t.Context(), doctor, patKen, in)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	e.au.Entries = nil

	t.Run("newest first, with image urls and an audit row", func(t *testing.T) {
		page, err := e.svc.SketchesOfPatient(t.Context(), doctor2, patKen, service.SketchQuery{}) // any doctor of the facility
		if err != nil || len(page.Rows) != 4 || page.Next != nil || page.Rows[0].ID != ids[3] || page.Rows[0].ImageURL == "" {
			t.Fatalf("%+v %v", page, err)
		}
		if got := e.au.Actions(); len(got) != 1 || got[0] != "sketch.read" || e.au.Entries[0].PatientID != patKen {
			t.Errorf("audit: %v", got)
		}
	})
	t.Run("compare: previous sketch of the same template", func(t *testing.T) {
		page, err := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{TemplateID: "face-front", Limit: 2})
		if err != nil || len(page.Rows) != 2 || page.Rows[0].ID != ids[3] || page.Rows[1].ID != ids[1] || page.Next == nil {
			t.Fatalf("%+v %v", page, err)
		}
		next, err := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{TemplateID: "face-front", Limit: 2, Cursor: page.Next})
		if err != nil || len(next.Rows) != 1 || next.Rows[0].ID != ids[0] || next.Next != nil {
			t.Fatalf("%+v %v", next, err)
		}
	})
	t.Run("filters", func(t *testing.T) {
		page, _ := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{VisitID: visKen})
		if len(page.Rows) != 1 || page.Rows[0].ID != ids[1] {
			t.Errorf("by visit: %+v", page.Rows)
		}
		page, _ = e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{RecordID: rec.ID})
		if len(page.Rows) != 1 || page.Rows[0].ID != ids[1] {
			t.Errorf("by record: %+v", page.Rows)
		}
	})
	t.Run("bad queries", func(t *testing.T) {
		for _, q := range []service.SketchQuery{{TemplateID: "nope"}, {VisitID: "x"}, {RecordID: "x"}, {Limit: 101}, {Limit: -1}} {
			if _, err := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, q); !errors.As(err, new(*domain.ValidationError)) {
				t.Errorf("%+v: %v", q, err)
			}
		}
	})
	t.Run("roles and facility", func(t *testing.T) {
		for _, p := range []authctx.Principal{nurse, front, admin} {
			if _, err := e.svc.SketchesOfPatient(t.Context(), p, patKen, service.SketchQuery{}); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s list: %v", p.Role, err)
			}
			if _, err := e.svc.GetSketch(t.Context(), p, ids[0]); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s get: %v", p.Role, err)
			}
		}
		if _, err := e.svc.SketchesOfPatient(t.Context(), doctorB, patKen, service.SketchQuery{}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("other facility list: %v", err)
		}
		if _, err := e.svc.GetSketch(t.Context(), doctorB, ids[0]); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("other facility get: %v", err)
		}
		if _, err := e.svc.GetSketch(t.Context(), doctor, "nope"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("bad id: %v", err)
		}
	})
	t.Run("get", func(t *testing.T) {
		e.au.Entries = nil
		v, err := e.svc.GetSketch(t.Context(), doctor2, ids[2])
		if err != nil || v.ID != ids[2] || v.TemplateID != "body" || v.ImageURL == "" {
			t.Fatalf("%+v %v", v, err)
		}
		if e.au.Entries[0].Action != "sketch.read" || e.au.Entries[0].ResourceID != ids[2] {
			t.Errorf("audit: %+v", e.au.Entries)
		}
	})
	t.Run("audit failure gives no data", func(t *testing.T) {
		e.au.Err = errors.New("db down")
		defer func() { e.au.Err = nil }()
		if _, err := e.svc.GetSketch(t.Context(), doctor, ids[0]); err == nil {
			t.Error("got data without an audit row")
		}
		if _, err := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{}); err == nil {
			t.Error("got a list without an audit row")
		}
	})

	t.Run("remove", func(t *testing.T) {
		e.au.Entries = nil
		if err := e.svc.RemoveSketch(t.Context(), doctor2, ids[0]); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("another doctor: %v", err)
		}
		for _, p := range []authctx.Principal{nurse, front} {
			if err := e.svc.RemoveSketch(t.Context(), p, ids[0]); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s: %v", p.Role, err)
			}
		}
		if err := e.svc.RemoveSketch(t.Context(), doctorB, ids[0]); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("other facility: %v", err)
		}
		if err := e.svc.RemoveSketch(t.Context(), adminB, ids[0]); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("admin of other facility: %v", err)
		}
		if len(e.au.Entries) != 0 {
			t.Fatalf("refused removals were audited: %v", e.au.Actions())
		}
		if err := e.svc.RemoveSketch(t.Context(), doctor, ids[0]); err != nil {
			t.Fatalf("creator: %v", err)
		}
		if err := e.svc.RemoveSketch(t.Context(), admin, ids[2]); err != nil {
			t.Fatalf("admin: %v", err)
		}
		if got := e.au.Actions(); len(got) != 2 || got[0] != "sketch.remove" || e.au.Entries[0].ResourceID != ids[0] || e.au.Entries[0].PatientID != patKen {
			t.Errorf("audit: %v", got)
		}
		if err := e.svc.RemoveSketch(t.Context(), doctor, ids[0]); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("twice: %v", err)
		}
		if _, err := e.svc.GetSketch(t.Context(), doctor, ids[0]); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("get removed: %v", err)
		}
		page, _ := e.svc.SketchesOfPatient(t.Context(), doctor, patKen, service.SketchQuery{})
		if len(page.Rows) != 2 {
			t.Errorf("removed sketches are listed: %d", len(page.Rows))
		}
	})
}

// CanReadSketchFile is the files module's authorizer: only doctors of the sketch's facility, never for a removed sketch.
func TestCanReadSketchFile(t *testing.T) {
	e := newSketchEnv(t)
	v, err := e.svc.CreateSketch(t.Context(), doctor, patKen, e.input(doctor))
	if err != nil {
		t.Fatal(err)
	}
	e.au.Entries = nil
	for _, c := range []struct {
		name string
		who  authctx.Principal
		id   string
		want bool
	}{
		{"creator", doctor, v.ID, true},
		{"another doctor of the facility", doctor2, v.ID, true},
		{"doctor of another facility", doctorB, v.ID, false},
		{"admin of another facility", adminB, v.ID, false},
		{"nurse", nurse, v.ID, false},
		{"front desk", front, v.ID, false},
		{"not a uuid", doctor, "x", false},
		{"unknown sketch", doctor, "a9999999-0000-4000-8000-000000000000", false},
	} {
		got, err := e.svc.CanReadSketchFile(t.Context(), c.who, c.id)
		if err != nil || got != c.want {
			t.Errorf("%s: %v %v", c.name, got, err)
		}
	}
	if len(e.au.Entries) != 0 {
		t.Error("the authorizer must not audit (the files module audits the download)")
	}
	if err := e.svc.RemoveSketch(t.Context(), doctor, v.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.svc.CanReadSketchFile(t.Context(), doctor, v.ID); got {
		t.Error("a removed sketch image must not be readable")
	}
}
