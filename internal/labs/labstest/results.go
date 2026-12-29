package labstest

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

// The in-memory results follow the database: a result row per ordered test (created with the order in memstore.go),
// one lock for every write, the order completes with its last test and SaveResult reports the last held result of a
// visit. Day filters compare UTC dates here.

func cloneResult(r domain.Result) domain.Result {
	r.Values = slices.Clone(r.Values)
	r.Analytes = slices.Clone(r.Analytes)
	return r
}

// syncOrder copies the order state the results mirror (the visit hold and the order status).
func (s *Store) syncOrder(o *domain.Order) {
	for _, it := range o.Items {
		if r, ok := s.results[it.ResultID]; ok {
			r.WaitForVisit, r.OrderStatus = o.WaitForVisit, o.Status
		}
	}
}

func (s *Store) result(facilityID, id string) (*domain.Result, error) {
	r, ok := s.results[id]
	if !ok || s.owner[r.OrderID] != facilityID {
		return nil, domain.ErrNotFound
	}
	return r, nil
}

func (s *Store) matches(facilityID string, r *domain.Result, f domain.ResultFilter, withStatus bool) bool {
	day := r.SortAt().UTC().Format("2006-01-02")
	switch {
	case s.owner[r.OrderID] != facilityID,
		r.Status == domain.ItemCancelled,
		f.PatientID != "" && r.Patient.ID != f.PatientID,
		f.OrderID != "" && r.OrderID != f.OrderID,
		f.Destination != "" && r.Destination != f.Destination,
		f.TestCode != "" && r.TestCode != f.TestCode,
		f.From != "" && day < f.From,
		f.To != "" && day > f.To,
		f.ResultedOnly && r.Status != domain.ItemResulted,
		withStatus && !r.Matches(f.Status):
		return false
	}
	return true
}

// ListResults filters and pages like the database.
func (s *Store) ListResults(_ context.Context, facilityID string, f domain.ResultFilter) ([]domain.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Result
	for _, r := range s.results {
		if s.matches(facilityID, r, f, true) {
			out = append(out, cloneResult(*r))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].SortAt().Equal(out[j].SortAt()) {
			return out[i].SortAt().After(out[j].SortAt())
		}
		return out[i].ID > out[j].ID
	})
	if f.Cursor != nil {
		var rest []domain.Result
		for _, r := range out {
			if r.SortAt().Before(f.Cursor.At) || (r.SortAt().Equal(f.Cursor.At) && r.ID < f.Cursor.ID) {
				rest = append(rest, r)
			}
		}
		out = rest
	}
	if f.Limit > 0 && len(out) > f.Limit+1 {
		out = out[:f.Limit+1]
	}
	return out, nil
}

// ResultCounts counts the tabs under every filter but the status.
func (s *Store) ResultCounts(_ context.Context, facilityID string, f domain.ResultFilter) (domain.ResultCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c domain.ResultCounts
	for _, r := range s.results {
		if !s.matches(facilityID, r, f, false) {
			continue
		}
		c.All++
		if r.Matches(domain.FilterPending) {
			c.Pending++
		}
		if r.Matches(domain.FilterToReview) {
			c.ToReview++
		}
		if r.Matches(domain.FilterAbnormal) {
			c.Abnormal++
		}
		if r.Matches(domain.FilterReviewed) {
			c.Reviewed++
		}
	}
	return c, nil
}

// GetResult returns a result of the facility.
func (s *Store) GetResult(_ context.Context, facilityID, id string) (domain.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.result(facilityID, id)
	if err != nil {
		return domain.Result{}, err
	}
	return cloneResult(*r), nil
}

func (s *Store) person(id string) *domain.Person {
	return &domain.Person{ID: id, FullName: s.People[id]}
}

// SaveResult stores an entry under the store lock.
func (s *Store) SaveResult(_ context.Context, facilityID, id string, in domain.ResultSave) (domain.Saved, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var saved domain.Saved
	r, err := s.result(facilityID, id)
	if err != nil {
		return saved, err
	}
	switch {
	case r.Status == domain.ItemCancelled:
		return saved, domain.ErrResultCancelled
	case r.Reviewed():
		return saved, domain.ErrAlreadyReviewed
	}
	saved.WasResulted, saved.PrevFlag = r.Status == domain.ItemResulted, r.Flag
	at := in.At.UTC()
	r.Status, r.Values, r.Flag, r.Comment, r.FileID = domain.ItemResulted, slices.Clone(in.Values), in.Flag, in.Comment, in.FileID
	if r.Values == nil {
		r.Values = []domain.Value{}
	}
	r.EnteredBy, r.EnteredAt, r.ResultedAt, r.Day = s.person(in.EnteredBy), &at, &at, at.Format("2006-01-02")
	if in.SetCollect && r.CollectedAt == nil {
		r.CollectedAt = &at
	}
	o := s.orders[r.OrderID]
	for i := range o.Items {
		if o.Items[i].ResultID == id {
			o.Items[i].Status = domain.ItemResulted
		}
	}
	waiting := false
	for _, it := range o.Items {
		waiting = waiting || it.Status == domain.ItemWaitingForSample || it.Status == domain.ItemSentExternal
	}
	if !waiting && o.Status == domain.OrderOpen {
		o.Status = domain.OrderCompleted
		s.syncOrder(o)
	}
	if o.WaitForVisit && o.VisitID != "" {
		pending := 0
		for _, other := range s.orders {
			if s.owner[other.ID] != facilityID || other.VisitID != o.VisitID || !other.WaitForVisit || other.Status == domain.OrderCancelled {
				continue
			}
			for _, it := range other.Items {
				if it.Status == domain.ItemWaitingForSample || it.Status == domain.ItemSentExternal {
					pending++
				}
			}
		}
		saved.LastHeld = pending == 0
	}
	saved.Result = cloneResult(*r)
	return saved, nil
}

// ReviewResult marks a resulted result reviewed.
func (s *Store) ReviewResult(_ context.Context, facilityID, id, reviewerID, interpretation string, at time.Time) (domain.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.result(facilityID, id)
	if err != nil {
		return domain.Result{}, err
	}
	switch {
	case r.Reviewed():
		return domain.Result{}, domain.ErrAlreadyReviewed
	case r.Status == domain.ItemCancelled:
		return domain.Result{}, domain.ErrResultCancelled
	case r.Status != domain.ItemResulted:
		return domain.Result{}, domain.ErrResultPending
	}
	t := at.UTC()
	r.ReviewedBy, r.ReviewedAt, r.Interpretation = s.person(reviewerID), &t, interpretation
	return cloneResult(*r), nil
}

// PatientValues lists values like the database does.
func (s *Store) PatientValues(_ context.Context, facilityID, patientID string, q domain.ValueQuery) ([]domain.ValuePoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type row struct {
		p  domain.ValuePoint
		at time.Time
	}
	var rows []row
	for _, r := range s.results {
		if s.owner[r.OrderID] != facilityID || r.Patient.ID != patientID || r.Status != domain.ItemResulted {
			continue
		}
		day := r.ResultedAt.UTC().Format("2006-01-02")
		if q.From != "" && day < q.From || q.To != "" && day > q.To {
			continue
		}
		for _, v := range r.Values {
			if q.Code == "" || v.AnalyteCode == q.Code {
				rows = append(rows, row{domain.ValuePoint{Date: day, AnalyteCode: v.AnalyteCode, Name: v.Name, Unit: v.Unit, Value: v.Value,
					RefLow: v.RefLow, RefHigh: v.RefHigh, Flag: v.Flag, ResultID: r.ID}, *r.ResultedAt})
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { // newest first
		if !rows[i].at.Equal(rows[j].at) {
			return rows[i].at.After(rows[j].at)
		}
		return rows[i].p.ResultID > rows[j].p.ResultID
	})
	out := []domain.ValuePoint{}
	if q.Latest {
		seen := map[string]bool{}
		for _, r := range rows {
			if !seen[r.p.AnalyteCode] {
				seen[r.p.AnalyteCode] = true
				out = append(out, r.p)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].AnalyteCode < out[j].AnalyteCode })
		if q.Limit > 0 && len(out) > q.Limit {
			out = out[:q.Limit]
		}
		return out, nil
	}
	if q.Limit > 0 && len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	for i := len(rows) - 1; i >= 0; i-- {
		out = append(out, rows[i].p)
	}
	return out, nil
}

// PendingForPatient counts tests still waiting.
func (s *Store) PendingForPatient(_ context.Context, facilityID, patientID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.results {
		if s.owner[r.OrderID] == facilityID && r.Patient.ID == patientID && r.Pending() {
			n++
		}
	}
	return n, nil
}

// Files is an in-memory domain.Files: uploaded files by id, claimed by Attach.
type Files struct {
	mu   sync.Mutex
	rows map[string]*fileRow
	// LinkErr is returned by Link when set.
	LinkErr error
}

type fileRow struct {
	owner, attachedTo, name string
	info                    domain.FileInfo
}

// NewFiles returns an empty fake.
func NewFiles() *Files { return &Files{rows: map[string]*fileRow{}} }

// Add registers a ready, unattached upload of a user.
func (f *Files) Add(userID, name string, info domain.FileInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[info.ID] = &fileRow{owner: userID, name: name, info: info}
}

// AttachedTo returns the result a file was claimed by ("" when unclaimed).
func (f *Files) AttachedTo(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rows[id]; ok {
		return r.attachedTo
	}
	return ""
}

// Uploaded returns a ready, unattached file of the user.
func (f *Files) Uploaded(_ context.Context, userID, fileID string) (domain.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[fileID]
	if !ok || r.owner != userID || r.attachedTo != "" {
		return domain.FileInfo{}, domain.ErrNotFound
	}
	return r.info, nil
}

// Attach claims the file.
func (f *Files) Attach(_ context.Context, userID, fileID, resultID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[fileID]
	if !ok || r.owner != userID || r.attachedTo != "" {
		return domain.ErrNotFound
	}
	r.attachedTo = resultID
	return nil
}

// Link returns a fixed-shape signed URL.
func (f *Files) Link(_ context.Context, _, _, _, fileID string) (domain.FileLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LinkErr != nil {
		return domain.FileLink{}, f.LinkErr
	}
	r, ok := f.rows[fileID]
	if !ok {
		return domain.FileLink{}, domain.ErrNotFound
	}
	return domain.FileLink{FileID: fileID, Name: r.name, Size: r.info.SizeBytes, URL: "https://files.test/" + fileID + "?sig=x",
		ExpiresAt: time.Date(2026, 12, 2, 3, 30, 0, 0, time.UTC)}, nil
}
