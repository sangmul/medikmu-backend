// Package service implements the public doctor directory (#26): list, detail, reviews and slots for signed-in users.
// The directory exposes no personal health data, so reads are not audited; the HTTP layer rate limits them per user.
package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/directory/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// ErrForbidden is returned when there is no signed-in user. The routes already require a token, so this only guards
// service callers that pass an empty principal.
var ErrForbidden = errors.New("forbidden")

// Service is the directory.
type Service struct {
	store domain.Store
	slots domain.Slots
	now   func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds the service. slots may be nil: doctors then have no next_slots and /slots is empty.
func New(store domain.Store, slots domain.Slots, opts ...Option) *Service {
	s := &Service{store: store, slots: slots, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func signedIn(who authctx.Principal) bool { return who.UserID != "" }

func invalid(fields map[string]string) error { return &domain.ValidationError{Fields: fields} }

// Listed is a doctor with the next free slots (soonest first, UTC, at most domain.NextSlots).
type Listed struct {
	domain.Doctor
	NextSlots []time.Time
}

// ListInput is the directory query.
type ListInput struct {
	Query          string
	Specialty      string
	FacilityID     string
	AvailableToday bool
	VideoOnly      bool
	Sort           string
	Limit          int
	Cursor         string
}

// Page is one page of the list. Next is "" on the last page.
type Page struct {
	Doctors []Listed
	Next    string
}

var uuidShape = func(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}

// freeSlots returns the doctor's free slots over the next LookaheadDays days (UTC, soonest first) and whether today has one.
// next_slots and /slots share the schedule module's computation, so they cannot disagree.
func (s *Service) freeSlots(ctx context.Context, d domain.Doctor) (free []time.Time, today bool, err error) {
	if s.slots == nil {
		return nil, false, nil
	}
	loc, err := time.LoadLocation(d.Facility.Timezone)
	if err != nil {
		return nil, false, fmt.Errorf("load facility time zone: %w", err)
	}
	from := s.now().In(loc)
	_, days, err := s.slots.Range(ctx, d.Facility.ID, d.UserID, from.Format(time.DateOnly), from.AddDate(0, 0, domain.LookaheadDays-1).Format(time.DateOnly))
	if err != nil {
		return nil, false, fmt.Errorf("doctor slots: %w", err)
	}
	for _, day := range days {
		for _, sl := range day.Slots {
			if !sl.Available {
				continue
			}
			free = append(free, sl.StartsAt)
			if day.Date == from.Format(time.DateOnly) {
				today = true
			}
		}
	}
	slices.SortFunc(free, func(a, b time.Time) int { return a.Compare(b) })
	return free, today, nil
}

// List returns listed doctors. At most domain.MaxCandidates doctors (by name) are considered per call, so on a very large
// directory a broad query may omit some: narrow it with q, specialty or facility_id.
func (s *Service) List(ctx context.Context, who authctx.Principal, in ListInput) (Page, error) {
	if !signedIn(who) {
		return Page{}, ErrForbidden
	}
	fields := map[string]string{}
	if in.Specialty != "" {
		if _, ok := domain.SpecialtyLabels[in.Specialty]; !ok {
			fields["specialty"] = "spesialisasi tidak dikenal"
		}
	}
	if in.FacilityID != "" && !uuidShape(in.FacilityID) {
		fields["facility_id"] = "harus berupa id yang valid"
	}
	sortBy := in.Sort
	if sortBy == "" {
		sortBy = domain.SortSoonest
	}
	if !slices.Contains([]string{domain.SortSoonest, domain.SortRating, domain.SortFee}, sortBy) {
		fields["sort"] = "harus soonest, rating atau fee"
	}
	limit := in.Limit
	if limit == 0 {
		limit = domain.DefaultLimit
	}
	if limit < 1 || limit > domain.MaxLimit {
		fields["limit"] = fmt.Sprintf("harus antara 1 dan %d", domain.MaxLimit)
	}
	offset, ok := decodeOffset(in.Cursor)
	if !ok {
		fields["cursor"] = "tidak valid"
	}
	if utf8.RuneCountInString(in.Query) > domain.MaxQueryRunes {
		fields["q"] = fmt.Sprintf("maksimal %d karakter", domain.MaxQueryRunes)
	}
	if len(fields) > 0 {
		return Page{}, invalid(fields)
	}
	docs, err := s.store.Candidates(ctx, domain.Filter{Query: strings.TrimSpace(in.Query), Specialty: in.Specialty, FacilityID: in.FacilityID,
		VideoOnly: in.VideoOnly, Limit: domain.MaxCandidates})
	if err != nil {
		return Page{}, err
	}
	all := make([]Listed, 0, len(docs))
	for _, d := range docs {
		free, today, err := s.freeSlots(ctx, d)
		if err != nil {
			return Page{}, err
		}
		if in.AvailableToday && !today {
			continue
		}
		l := Listed{Doctor: d, NextSlots: free}
		if len(l.NextSlots) > domain.NextSlots {
			l.NextSlots = l.NextSlots[:domain.NextSlots]
		}
		all = append(all, l)
	}
	sortListed(all, sortBy)
	if offset > len(all) {
		offset = len(all)
	}
	page := Page{Doctors: all[offset:]}
	if len(page.Doctors) > limit {
		page.Doctors = page.Doctors[:limit]
		page.Next = encodeOffset(offset + limit)
	}
	return page, nil
}

func sortListed(l []Listed, by string) {
	name := func(a, b Listed) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	}
	sort.SliceStable(l, func(i, j int) bool {
		a, b := l[i], l[j]
		switch by {
		case domain.SortRating:
			switch {
			case (a.Rating == nil) != (b.Rating == nil):
				return a.Rating != nil
			case a.Rating != nil && *a.Rating != *b.Rating:
				return *a.Rating > *b.Rating
			case a.ReviewCount != b.ReviewCount:
				return a.ReviewCount > b.ReviewCount
			}
		case domain.SortFee:
			if a.FeeInPerson != b.FeeInPerson {
				return a.FeeInPerson < b.FeeInPerson
			}
		default:
			switch {
			case (len(a.NextSlots) == 0) != (len(b.NextSlots) == 0):
				return len(a.NextSlots) > 0
			case len(a.NextSlots) > 0 && !a.NextSlots[0].Equal(b.NextSlots[0]):
				return a.NextSlots[0].Before(b.NextSlots[0])
			}
		}
		return name(a, b) < 0
	})
}

func encodeOffset(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o" + strconv.Itoa(n)))
}

func decodeOffset(c string) (int, bool) {
	if c == "" {
		return 0, true
	}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(raw) < 2 || raw[0] != 'o' {
		return 0, false
	}
	n, err := strconv.Atoi(string(raw[1:]))
	return n, err == nil && n >= 0
}

// Specialties returns the filter chips: only specialties with a listed doctor.
func (s *Service) Specialties(ctx context.Context, who authctx.Principal) ([]domain.Specialty, error) {
	if !signedIn(who) {
		return nil, ErrForbidden
	}
	codes, err := s.store.Specialties(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Specialty, 0, len(codes))
	for _, c := range codes {
		out = append(out, domain.Specialty{Code: c, Label: domain.SpecialtyLabels[c]})
	}
	return out, nil
}

// Detail is a listed doctor with the latest reviews.
type Detail struct {
	Listed
	Reviews []domain.Review
}

func (s *Service) find(ctx context.Context, id string) (domain.Doctor, error) {
	if !uuidShape(id) {
		return domain.Doctor{}, domain.ErrNotFound
	}
	return s.store.Doctor(ctx, id)
}

// Get returns one listed doctor.
func (s *Service) Get(ctx context.Context, who authctx.Principal, id string) (Detail, error) {
	if !signedIn(who) {
		return Detail{}, ErrForbidden
	}
	d, err := s.find(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	free, _, err := s.freeSlots(ctx, d)
	if err != nil {
		return Detail{}, err
	}
	out := Detail{Listed: Listed{Doctor: d, NextSlots: free}}
	if len(out.NextSlots) > domain.NextSlots {
		out.NextSlots = out.NextSlots[:domain.NextSlots]
	}
	rv, err := s.store.Reviews(ctx, d.ID, nil, domain.LatestReviews)
	if err != nil {
		return Detail{}, err
	}
	out.Reviews = rv[:min(len(rv), domain.LatestReviews)]
	return out, nil
}

// ReviewPage is a page of reviews.
type ReviewPage struct {
	Reviews []domain.Review
	Next    string
}

// Reviews pages the reviews of a listed doctor, newest first.
func (s *Service) Reviews(ctx context.Context, who authctx.Principal, id string, limit int, cursor string) (ReviewPage, error) {
	if !signedIn(who) {
		return ReviewPage{}, ErrForbidden
	}
	fields := map[string]string{}
	if limit == 0 {
		limit = domain.DefaultReviews
	}
	if limit < 1 || limit > domain.MaxReviews {
		fields["limit"] = fmt.Sprintf("harus antara 1 dan %d", domain.MaxReviews)
	}
	cur, ok := decodeReviewCursor(cursor)
	if !ok {
		fields["cursor"] = "tidak valid"
	}
	d, err := s.find(ctx, id)
	if err != nil {
		return ReviewPage{}, err
	}
	if len(fields) > 0 {
		return ReviewPage{}, invalid(fields)
	}
	rows, err := s.store.Reviews(ctx, d.ID, cur, limit)
	if err != nil {
		return ReviewPage{}, err
	}
	page := ReviewPage{Reviews: rows}
	if len(rows) > limit {
		page.Reviews = rows[:limit]
		last := page.Reviews[limit-1]
		page.Next = base64.RawURLEncoding.EncodeToString([]byte(last.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + last.ID))
	}
	return page, nil
}

func decodeReviewCursor(c string) (*domain.ReviewCursor, bool) {
	if c == "" {
		return nil, true
	}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return nil, false
	}
	at, id, ok := strings.Cut(string(raw), "|")
	t, err := time.Parse(time.RFC3339Nano, at)
	if !ok || err != nil || !uuidShape(id) {
		return nil, false
	}
	return &domain.ReviewCursor{CreatedAt: t, ID: strings.ToLower(id)}, true
}

// SlotsResult is the grid of a doctor over a date range.
type SlotsResult struct {
	DoctorID  string
	Timezone  string
	VisitType string
	Days      []domain.SlotDay
}

// Slots returns the doctor's slot grid for the patient app: `from` defaults to today in the facility's time zone and `to`
// to from+13 days (at most 31 days in all). Taken slots are returned with Available false; past slots are omitted.
func (s *Service) Slots(ctx context.Context, who authctx.Principal, id, from, to, visitType string) (SlotsResult, error) {
	if !signedIn(who) {
		return SlotsResult{}, ErrForbidden
	}
	d, err := s.find(ctx, id)
	if err != nil {
		return SlotsResult{}, err
	}
	loc, err := time.LoadLocation(d.Facility.Timezone)
	if err != nil {
		return SlotsResult{}, fmt.Errorf("load facility time zone: %w", err)
	}
	fields := map[string]string{}
	if visitType == "" {
		visitType = domain.VisitInPerson
	}
	if visitType != domain.VisitInPerson && visitType != domain.VisitVideo {
		fields["visit_type"] = "harus in_person atau video"
	}
	today := s.now().In(loc)
	f, ferr := parseOr(from, today)
	t, terr := parseOr(to, f.AddDate(0, 0, domain.LookaheadDays-1))
	switch {
	case ferr != nil:
		fields["from"] = "format YYYY-MM-DD"
	case terr != nil:
		fields["to"] = "format YYYY-MM-DD"
	case t.Before(f):
		fields["from"] = "tidak boleh setelah to"
	case int(t.Sub(f).Hours()/24)+1 > domain.MaxSlotDays:
		fields["to"] = fmt.Sprintf("rentang maksimal %d hari", domain.MaxSlotDays)
	}
	if len(fields) > 0 {
		return SlotsResult{}, invalid(fields)
	}
	if visitType == domain.VisitVideo && !d.SupportsVideo() {
		return SlotsResult{}, &domain.ValidationError{Code: "visit_type_unsupported", Fields: map[string]string{"visit_type": "dokter ini tidak menerima konsultasi video"}}
	}
	out := SlotsResult{DoctorID: d.ID, Timezone: d.Facility.Timezone, VisitType: visitType, Days: []domain.SlotDay{}}
	if s.slots == nil {
		return out, nil
	}
	_, days, err := s.slots.Range(ctx, d.Facility.ID, d.UserID, f.Format(time.DateOnly), t.Format(time.DateOnly))
	if err != nil {
		return SlotsResult{}, fmt.Errorf("doctor slots: %w", err)
	}
	for _, day := range days {
		if day.Slots == nil {
			day.Slots = []domain.Slot{}
		}
		out.Days = append(out.Days, day)
	}
	return out, nil
}

func parseOr(v string, def time.Time) (time.Time, error) {
	if v == "" {
		return time.Date(def.Year(), def.Month(), def.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	return time.Parse(time.DateOnly, v)
}

// Bookable resolves the public doctor id of a listed, bookable doctor for the booking flow. Like the schedule facts it
// takes no principal: the booking service has authorized the caller.
func (s *Service) Bookable(ctx context.Context, id string) (domain.Doctor, error) {
	return s.find(ctx, id)
}

// ByUser resolves a doctor of a facility for rendering a booking made earlier, listed or not.
func (s *Service) ByUser(ctx context.Context, facilityID, userID string) (domain.Doctor, error) {
	return s.store.DoctorByUser(ctx, facilityID, userID)
}

// Grid returns the doctor's slot grid over [from, to] for the booking flow: the same computation as /slots.
func (s *Service) Grid(ctx context.Context, d domain.Doctor, from, to string) ([]domain.SlotDay, error) {
	if s.slots == nil {
		return nil, nil
	}
	_, days, err := s.slots.Range(ctx, d.Facility.ID, d.UserID, from, to)
	return days, err
}
