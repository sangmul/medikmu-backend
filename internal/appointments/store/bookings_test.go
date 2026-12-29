package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

func newAccount(t *testing.T, pool *pgxpool.Pool) (user, member string) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Ibu') RETURNING id::text`,
		fmt.Sprintf("acc-%d@example.com", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila', 'child', 'F', '2024-07-14') RETURNING id::text`, user).Scan(&member); err != nil {
		t.Fatal(err)
	}
	return user, member
}

func TestBookerQueries(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. Anindya", "doctor")
	userA, memA := newAccount(t, pool)
	userB, memB := newAccount(t, pool)
	now := base.Add(-48 * time.Hour)

	book := func(user, member string, start time.Time, code string) domain.Appointment {
		a := booking(fac, doc, "", start, 30)
		a.Source, a.BookedByUserID, a.FamilyMemberID, a.BookingCode = domain.SourceBooking, user, member, code
		a.RequestedPatient = &domain.RequestedPatient{FullName: "Salsabila", BirthDate: "2024-07-14", Sex: "F", FamilyMemberID: member}
		a.ReasonCode, a.ReasonNote = "vaccination", "MR dose 2"
		fee := int64(150000)
		a.FeeAmount = &fee
		got, err := st.Create(ctx, a, user)
		if err != nil {
			t.Fatalf("create %s: %v", code, err)
		}
		return got
	}
	first := book(userA, memA, base, "AP-0001")
	if first.ReasonCode != "vaccination" || first.ReasonNote != "MR dose 2" || first.FeeAmount == nil || *first.FeeAmount != 150000 {
		t.Fatalf("booking fields: %+v", first)
	}
	later := book(userA, memA, base.Add(24*time.Hour), "AP-0002")
	past := book(userA, memA, base.Add(-72*time.Hour), "AP-0003")
	other := book(userB, memB, base.Add(time.Hour), "AP-0004")

	// Ownership: a stranger's id and a malformed id are both not found.
	if _, err := st.BookerGet(ctx, userA, first.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{other.ID, "nope"} {
		if _, err := st.BookerGet(ctx, userA, id); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
	// Order: upcoming ascending, then past descending; limit+1 rows tell the caller there is a next page.
	all, err := st.BookerList(ctx, userA, domain.BookerFilter{Scope: "all", Now: now, Limit: 10})
	if err != nil || len(all) != 3 || all[0].ID != first.ID || all[1].ID != later.ID || all[2].ID != past.ID {
		t.Fatalf("all: %v %v", ids(all), err)
	}
	if page, _ := st.BookerList(ctx, userA, domain.BookerFilter{Scope: "all", Now: now, Limit: 2}); len(page) != 3 {
		t.Errorf("limit+1: %d", len(page))
	}
	if page, _ := st.BookerList(ctx, userA, domain.BookerFilter{Scope: "all", Now: now, Limit: 2, Offset: 2}); len(page) != 1 || page[0].ID != past.ID {
		t.Errorf("offset: %v", ids(page))
	}
	if up, _ := st.BookerList(ctx, userA, domain.BookerFilter{Scope: "upcoming", Now: now, Limit: 10}); len(up) != 2 {
		t.Errorf("upcoming: %v", ids(up))
	}
	if pa, _ := st.BookerList(ctx, userA, domain.BookerFilter{Scope: "past", Now: now, Limit: 10}); len(pa) != 1 || pa[0].ID != past.ID {
		t.Errorf("past: %v", ids(pa))
	}
	if m, _ := st.BookerList(ctx, userA, domain.BookerFilter{Scope: "all", FamilyMemberID: memB, Now: now, Limit: 10}); len(m) != 0 {
		t.Errorf("member filter: %v", ids(m))
	}

	if n, err := st.CountBookedSince(ctx, userA, time.Now().Add(-time.Hour)); err != nil || n != 3 {
		t.Errorf("count: %d %v", n, err)
	}
	dup, err := st.DuplicateBooking(ctx, userA, memA, fac, doc, base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || !dup {
		t.Errorf("duplicate: %v %v", dup, err)
	}
	if dup, _ := st.DuplicateBooking(ctx, userA, memA, fac, doc, base.Add(time.Hour), base.Add(3*time.Hour)); dup {
		t.Error("nothing in that window")
	}
	if dup, _ := st.DuplicateBooking(ctx, userB, memA, fac, doc, base.Add(-time.Hour), base.Add(time.Hour)); dup {
		t.Error("another account's member")
	}

	// The queue counts only checked-in visits of the day that start earlier.
	if n, _ := st.QueueAhead(ctx, fac, doc, base.Add(-8*time.Hour), base.Add(16*time.Hour), base.Add(2*time.Hour)); n != 0 {
		t.Errorf("nobody checked in: %d", n)
	}
	if _, err := st.Transition(ctx, fac, first.ID, domain.Transition{From: []string{domain.StatusBooked}, To: domain.StatusWaiting, At: base, Unlinked: true}); err != nil {
		t.Fatalf("unlinked check-in: %v", err)
	}
	if _, err := st.Transition(ctx, fac, later.ID, domain.Transition{From: []string{domain.StatusBooked}, To: domain.StatusWaiting, At: base}); !errors.Is(err, domain.ErrPatientRequired) {
		t.Errorf("staff check-in still needs a patient: %v", err)
	}
	if n, _ := st.QueueAhead(ctx, fac, doc, base.Add(-8*time.Hour), base.Add(16*time.Hour), base.Add(2*time.Hour)); n != 1 {
		t.Errorf("one waiting: %d", n)
	}
	if n, _ := st.QueueAhead(ctx, fac, doc, base.Add(-8*time.Hour), base.Add(16*time.Hour), base); n != 0 {
		t.Errorf("only earlier starts count: %d", n)
	}
}

func ids(as []domain.Appointment) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.BookingCode
	}
	return out
}
