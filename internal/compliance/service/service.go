// Package service implements the compliance use cases. Authorization is here: the manager (admin) writes, doctors and
// finance read what their screens need. Every write leaves an audit row with ids only.
package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/compliance/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	roleAdmin   = "admin"
	roleDoctor  = "doctor"
	roleFinance = "finance"
	kindClinic  = "clinic"
	purposeFile = "permit_document"
)

var (
	dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// ErrFileRejected is what a Files adapter returns for a file that is not a ready, usable permit document.
var ErrFileRejected = errors.New("file rejected")

// Service holds the use cases.
type Service struct {
	store   domain.Store
	facs    domain.Facilities
	team    domain.Team
	creds   domain.Credentials
	files   domain.Files
	quality domain.Incidents
	audit   audit.Recorder
	now     func() time.Time
	zone    *time.Location
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithIncidents adds the incident and waste counters to the summary.
func WithIncidents(q domain.Incidents) Option { return func(s *Service) { s.quality = q } }

// WithFiles lets a paper carry a scanned document.
func WithFiles(f domain.Files) Option { return func(s *Service) { s.files = f } }

// New returns a Service. Dates are compared in Asia/Jakarta.
func New(store domain.Store, facs domain.Facilities, team domain.Team, creds domain.Credentials, rec audit.Recorder, opts ...Option) *Service {
	zone, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		zone = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, facs: facs, team: team, creds: creds, audit: rec, now: time.Now, zone: zone}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) today() time.Time { return s.now().In(s.zone) }

func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func allow(who authctx.Principal, roles ...string) error {
	if !who.HasFacility() {
		return domain.ErrForbidden
	}
	for _, r := range roles {
		if who.Role == r {
			return nil
		}
	}
	return domain.ErrForbidden
}

// requireClinic is the "clinics only" rule of the profile and the papers.
func (s *Service) requireClinic(ctx context.Context, who authctx.Principal) error {
	kind, err := s.facs.Kind(ctx, who.FacilityID)
	if err != nil {
		return fmt.Errorf("facility kind: %w", err)
	}
	if kind != kindClinic {
		return domain.ErrNotApplicable
	}
	return nil
}

// --- dates ---

// parseDay accepts only a real YYYY-MM-DD date.
func (s *Service) parseDay(v string) (time.Time, bool) {
	if !dateRe.MatchString(v) {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02", v, s.zone)
	if err != nil || t.Format("2006-01-02") != v {
		return time.Time{}, false
	}
	return t, true
}

func (s *Service) midnight() time.Time {
	t := s.today()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, s.zone)
}

// checkEnd validates an end date: a real date at most MaxYearsAhead years ahead.
func (s *Service) checkEnd(v string) string {
	t, ok := s.parseDay(v)
	if !ok {
		return "must be a real date (YYYY-MM-DD)"
	}
	if t.After(s.midnight().AddDate(domain.MaxYearsAhead, 0, 0)) {
		return fmt.Sprintf("must be within %d years", domain.MaxYearsAhead)
	}
	return ""
}

// --- profile ---

// Profile returns the clinic's profile. Admin, doctor and finance; clinics only.
func (s *Service) Profile(ctx context.Context, who authctx.Principal) (domain.Profile, error) {
	if err := allow(who, roleAdmin, roleDoctor, roleFinance); err != nil {
		return domain.Profile{}, err
	}
	if err := s.requireClinic(ctx, who); err != nil {
		return domain.Profile{}, err
	}
	p, found, err := s.store.Profile(ctx, who.FacilityID)
	if err != nil {
		return domain.Profile{}, err
	}
	if !found {
		return domain.DefaultProfile(), nil
	}
	return p, nil
}

// SaveProfile replaces the profile. Admin only; clinics only.
func (s *Service) SaveProfile(ctx context.Context, who authctx.Principal, in domain.Profile) (domain.Profile, error) {
	if err := allow(who, roleAdmin); err != nil {
		return domain.Profile{}, err
	}
	if err := s.requireClinic(ctx, who); err != nil {
		return domain.Profile{}, err
	}
	in.OpsLead = strings.TrimSpace(in.OpsLead)
	bad := map[string]string{}
	switch in.Surgery {
	case "none", "minor", "major":
	default:
		bad["surgery"] = "must be none, minor or major"
	}
	if in.Beds < 0 || in.Beds > 2000 {
		bad["beds"] = "must be 0 to 2000"
	} else if in.Inpatient && in.Beds == 0 {
		bad["beds"] = "must be above 0 for an inpatient clinic"
	}
	for name, n := range map[string]int{"nutritionists": in.Nutritionists, "lab_techs": in.LabTechs, "midwives": in.Midwives} {
		if n < 0 || n > 999 {
			bad[name] = "must be 0 to 999"
		}
	}
	if utf8.RuneCountInString(in.OpsLead) > 120 {
		bad["ops_lead"] = "at most 120 characters"
	}
	for name, v := range map[string]string{"waste_mou_until": in.WasteMOUUntil, "permit_date": in.PermitDate} {
		if v == "" {
			continue
		}
		if _, ok := s.parseDay(v); !ok {
			bad[name] = "must be a real date (YYYY-MM-DD)"
		}
	}
	if len(in.Confirmed) > 100 {
		bad["confirmed"] = "at most 100 entries"
	}
	for k := range in.Confirmed {
		if k == "" || utf8.RuneCountInString(k) > 60 {
			bad["confirmed"] = "requirement ids must be 1 to 60 characters"
		}
	}
	if len(bad) > 0 {
		return domain.Profile{}, &domain.ValidationError{Fields: bad}
	}
	if in.Confirmed == nil {
		in.Confirmed = map[string]bool{}
	}
	if err := s.store.SaveProfile(ctx, who.FacilityID, who.UserID, in); err != nil {
		return domain.Profile{}, err
	}
	if err := s.record(ctx, who, "compliance.profile.update", "compliance_profile", who.FacilityID, nil); err != nil {
		return domain.Profile{}, err
	}
	return in, nil
}

// --- papers ---

// DocView is a paper with its computed state.
type DocView struct {
	Kind, Label, Reference, Date, Until, Note, FileID string
	HasEnd                                            bool
	State                                             string
	DaysLeft                                          *int
}

// Alert is a paper that is expiring or expired.
type Alert struct {
	Kind, Label, State, Until string
	DaysLeft                  int
}

func (s *Service) docView(k domain.DocKind, d domain.Doc, found bool) DocView {
	v := DocView{Kind: k.Kind, Label: k.Label, HasEnd: k.HasEnd, State: domain.StateNone}
	if !found || d.Reference == "" {
		return v
	}
	v.Reference, v.Date, v.Until, v.Note, v.FileID = d.Reference, d.Date, d.Until, d.Note, d.FileID
	v.State = domain.StateValid
	if k.HasEnd {
		v.State = domain.StateNoEnd
		if d.Until != "" {
			if n, ok := domain.DaysLeft(s.today(), d.Until, s.zone); ok {
				v.DaysLeft = &n
				v.State = domain.EndState(n)
			}
		}
	}
	return v
}

// Docs lists all five papers and the alerts. Admin, doctor and finance; clinics only.
func (s *Service) Docs(ctx context.Context, who authctx.Principal) ([]DocView, []Alert, error) {
	if err := allow(who, roleAdmin, roleDoctor, roleFinance); err != nil {
		return nil, nil, err
	}
	if err := s.requireClinic(ctx, who); err != nil {
		return nil, nil, err
	}
	return s.docs(ctx, who.FacilityID)
}

func (s *Service) docs(ctx context.Context, facilityID string) ([]DocView, []Alert, error) {
	stored, err := s.store.Docs(ctx, facilityID)
	if err != nil {
		return nil, nil, err
	}
	byKind := map[string]domain.Doc{}
	for _, d := range stored {
		byKind[d.Kind] = d
	}
	out := make([]DocView, 0, len(domain.DocKinds))
	alerts := []Alert{}
	for _, k := range domain.DocKinds {
		d, found := byKind[k.Kind]
		v := s.docView(k, d, found)
		out = append(out, v)
		if v.State == domain.StateExpiring || v.State == domain.StateExpired {
			alerts = append(alerts, Alert{Kind: k.Kind, Label: k.Label, State: v.State, Until: v.Until, DaysLeft: *v.DaysLeft})
		}
	}
	return out, alerts, nil
}

// DocInput is a PUT /compliance/docs/{kind}.
type DocInput struct{ Reference, Date, Until, Note, FileID string }

// SaveDoc saves or, with an empty reference, removes a paper. Admin only; clinics only.
func (s *Service) SaveDoc(ctx context.Context, who authctx.Principal, kind string, in DocInput) (DocView, error) {
	if err := allow(who, roleAdmin); err != nil {
		return DocView{}, err
	}
	if err := s.requireClinic(ctx, who); err != nil {
		return DocView{}, err
	}
	k, ok := domain.KindByName(kind)
	if !ok {
		return DocView{}, domain.ErrUnknownKind
	}
	in.Reference, in.Note = strings.TrimSpace(in.Reference), strings.TrimSpace(in.Note)
	if in.Reference == "" {
		if err := s.store.DeleteDoc(ctx, who.FacilityID, kind); err != nil {
			return DocView{}, err
		}
		if err := s.record(ctx, who, "compliance.doc.save", "compliance_doc", who.FacilityID, map[string]any{"kind": kind, "removed": true}); err != nil {
			return DocView{}, err
		}
		return s.docView(k, domain.Doc{}, false), nil
	}
	bad := map[string]string{}
	if utf8.RuneCountInString(in.Reference) > 120 {
		bad["reference"] = "at most 120 characters"
	}
	if utf8.RuneCountInString(in.Note) > 300 {
		bad["note"] = "at most 300 characters"
	}
	var date time.Time
	if in.Date != "" {
		t, ok := s.parseDay(in.Date)
		switch {
		case !ok:
			bad["date"] = "must be a real date (YYYY-MM-DD)"
		case t.After(s.midnight()):
			bad["date"] = "must not be in the future"
		default:
			date = t
		}
	}
	if in.Until != "" {
		switch {
		case !k.HasEnd:
			bad["until"] = "this paper has no end date"
		default:
			if msg := s.checkEnd(in.Until); msg != "" {
				bad["until"] = msg
			} else if u, _ := s.parseDay(in.Until); !date.IsZero() && u.Before(date) {
				bad["until"] = "must not be before the date"
			}
		}
	}
	if in.FileID != "" && !uuidRe.MatchString(in.FileID) {
		bad["file_id"] = "must be a file id"
	}
	if len(bad) > 0 {
		return DocView{}, &domain.ValidationError{Fields: bad}
	}
	if in.FileID != "" {
		if s.files == nil {
			return DocView{}, &domain.ValidationError{Fields: map[string]string{"file_id": "uploads are not available"}}
		}
		if err := s.files.AttachToFacility(ctx, who.UserID, who.FacilityID, purposeFile, []string{in.FileID}); err != nil {
			if errors.Is(err, ErrFileRejected) {
				return DocView{}, &domain.ValidationError{Fields: map[string]string{"file_id": "must be a ready permit_document upload"}}
			}
			return DocView{}, fmt.Errorf("attach permit document: %w", err)
		}
	}
	d := domain.Doc{Kind: kind, Reference: in.Reference, Date: in.Date, Until: in.Until, Note: in.Note, FileID: in.FileID}
	if err := s.store.SaveDoc(ctx, who.FacilityID, who.UserID, d); err != nil {
		return DocView{}, err
	}
	if err := s.record(ctx, who, "compliance.doc.save", "compliance_doc", who.FacilityID, map[string]any{"kind": kind, "removed": false}); err != nil {
		return DocView{}, err
	}
	return s.docView(k, d, true), nil
}

// --- permits ---

// PermitView is one permit of a person with its computed status.
type PermitView struct {
	Kind, Number, End, Status string
	DaysLeft                  *int
}

// PersonView is a team member with permit states.
type PersonView struct {
	UserID, Name, Role string
	Permits            []PermitView
}

// PermitsResult is GET /compliance/permits.
type PermitsResult struct {
	People     []PersonView
	Issues     int
	AlertCount int
}

func (s *Service) permitView(kind string, p domain.Permit) PermitView {
	v := PermitView{Kind: kind, Number: p.Number, End: p.End}
	switch {
	case p.Number == "":
		v.Status = domain.StateMissing
		v.End = ""
	case p.End == "":
		v.Status = domain.StateNoDate
	default:
		if n, ok := domain.DaysLeft(s.today(), p.End, s.zone); ok {
			v.DaysLeft = &n
			v.Status = domain.EndState(n)
		} else {
			v.Status = domain.StateNoDate
			v.End = ""
		}
	}
	return v
}

func (s *Service) people(ctx context.Context, facilityID string) ([]domain.Member, map[string]map[string]domain.Permit, error) {
	members, err := s.team.Members(ctx, facilityID)
	if err != nil {
		return nil, nil, fmt.Errorf("team: %w", err)
	}
	// One row per person; the first listed role that needs permits wins.
	seen := map[string]bool{}
	var list []domain.Member
	var ids []string
	for _, m := range members {
		if seen[m.UserID] || domain.PermitKindsFor(m.Role) == nil {
			continue
		}
		seen[m.UserID] = true
		list = append(list, m)
		ids = append(ids, m.UserID)
	}
	sort.SliceStable(list, func(i, j int) bool { return strings.ToLower(list[i].FullName) < strings.ToLower(list[j].FullName) })
	stored, err := s.creds.Permits(ctx, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("permits: %w", err)
	}
	return list, stored, nil
}

func (s *Service) personView(m domain.Member, stored map[string]domain.Permit) PersonView {
	pv := PersonView{UserID: m.UserID, Name: m.FullName, Role: m.Role}
	for _, k := range domain.PermitKindsFor(m.Role) {
		pv.Permits = append(pv.Permits, s.permitView(k, stored[k]))
	}
	return pv
}

func tally(people []PersonView) (issues, alerts int) {
	for _, p := range people {
		for _, pm := range p.Permits {
			if pm.Status != domain.StateValid {
				issues++
			}
			if pm.Status == domain.StateExpired || pm.Status == domain.StateExpiring {
				alerts++
			}
		}
	}
	return issues, alerts
}

// Permits lists the team's practice permits. Admin and finance.
func (s *Service) Permits(ctx context.Context, who authctx.Principal) (PermitsResult, error) {
	if err := allow(who, roleAdmin, roleFinance); err != nil {
		return PermitsResult{}, err
	}
	members, stored, err := s.people(ctx, who.FacilityID)
	if err != nil {
		return PermitsResult{}, err
	}
	res := PermitsResult{People: make([]PersonView, 0, len(members))}
	for _, m := range members {
		res.People = append(res.People, s.personView(m, stored[m.UserID]))
	}
	res.Issues, res.AlertCount = tally(res.People)
	return res, nil
}

// PermitPatch is one permit in a PUT: a field not Set keeps the stored value.
type PermitPatch struct {
	NumberSet bool
	Number    string
	EndSet    bool
	End       string
}

// SavePermits sets the permits of a member. Admin only.
func (s *Service) SavePermits(ctx context.Context, who authctx.Principal, userID string, patch map[string]PermitPatch) (PersonView, error) {
	if err := allow(who, roleAdmin); err != nil {
		return PersonView{}, err
	}
	if !uuidRe.MatchString(userID) {
		return PersonView{}, domain.ErrUserNotFound
	}
	members, stored, err := s.people(ctx, who.FacilityID)
	if err != nil {
		return PersonView{}, err
	}
	var target *domain.Member
	for i := range members {
		if members[i].UserID == userID {
			target = &members[i]
		}
	}
	if target == nil {
		return PersonView{}, domain.ErrUserNotFound
	}
	allowed := domain.PermitKindsFor(target.Role)
	bad := map[string]string{}
	next := map[string]domain.Permit{}
	for _, k := range allowed {
		next[k] = stored[userID][k]
	}
	for k, pp := range patch {
		cur, ok := next[k]
		if !ok {
			bad[k] = "not a permit of this person's role"
			continue
		}
		if pp.NumberSet {
			cur.Number = strings.TrimSpace(pp.Number)
			if utf8.RuneCountInString(cur.Number) > 60 {
				bad[k] = "at most 60 characters"
			}
		}
		if pp.EndSet {
			cur.End = pp.End
		}
		next[k] = cur
	}
	for k, p := range next {
		if p.End == "" {
			continue
		}
		if p.Number == "" {
			bad[k+"_end"] = "needs a number"
		} else if msg := s.checkEnd(p.End); msg != "" {
			bad[k+"_end"] = msg
		}
	}
	if len(bad) > 0 {
		return PersonView{}, &domain.ValidationError{Fields: bad}
	}
	if err := s.creds.SetPermits(ctx, userID, next); err != nil {
		return PersonView{}, fmt.Errorf("save permits: %w", err)
	}
	if err := s.record(ctx, who, "compliance.permit.save", "practitioner", userID, nil); err != nil {
		return PersonView{}, err
	}
	return s.personView(*target, next), nil
}

// --- summary ---

// Summary is the sidebar badge.
type Summary struct{ PermitAlerts, DocAlerts, OpenIncidents, OverdueIncidents, WasteOverdue int }

// Summary counts what needs attention. Admin only.
func (s *Service) Summary(ctx context.Context, who authctx.Principal) (Summary, error) {
	if err := allow(who, roleAdmin); err != nil {
		return Summary{}, err
	}
	var out Summary
	members, stored, err := s.people(ctx, who.FacilityID)
	if err != nil {
		return Summary{}, err
	}
	var views []PersonView
	for _, m := range members {
		views = append(views, s.personView(m, stored[m.UserID]))
	}
	_, out.PermitAlerts = tally(views)
	if s.quality != nil {
		var err error
		if out.OpenIncidents, out.OverdueIncidents, err = s.quality.OpenIncidents(ctx, who.FacilityID); err != nil {
			return Summary{}, fmt.Errorf("incident counts: %w", err)
		}
		if out.WasteOverdue, err = s.quality.OverdueWaste(ctx, who.FacilityID); err != nil {
			return Summary{}, fmt.Errorf("waste counts: %w", err)
		}
	}
	if kind, err := s.facs.Kind(ctx, who.FacilityID); err != nil {
		return Summary{}, fmt.Errorf("facility kind: %w", err)
	} else if kind == kindClinic {
		_, alerts, err := s.docs(ctx, who.FacilityID)
		if err != nil {
			return Summary{}, err
		}
		out.DocAlerts = len(alerts)
	}
	return out, nil
}
