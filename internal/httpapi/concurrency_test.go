package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kor1n3110/seat-booking/internal/booking"
	"github.com/Kor1n3110/seat-booking/internal/httpapi"
)

// TestConcurrentHoldSingleWinner is the portfolio's central proof: 50 real
// HTTP requests, 50 independent viewers, one start signal, PostgreSQL row locks.
func TestConcurrentHoldSingleWinner(t *testing.T) {
	f := newFixture(t, 5*time.Minute)
	assertSingleWinner(t, f, []string{f.server.URL})
}

func TestConcurrentHoldAcrossApplicationInstances(t *testing.T) {
	f := newFixture(t, 5*time.Minute)
	second := httptest.NewServer(httpapi.New(booking.NewStore(f.pool, f.ttl)))
	defer second.Close()
	assertSingleWinner(t, f, []string{f.server.URL, second.URL})
}

func assertSingleWinner(t *testing.T, f *fixture, baseURLs []string) {
	t.Helper()
	const viewers = 50
	type attempt struct {
		client               *http.Client
		session, key, target string
	}
	attempts := make([]attempt, viewers)
	for i := range attempts {
		client, session := newViewer(t, f)
		attempts[i] = attempt{client: client, session: session, key: booking.NewUUID(), target: baseURLs[i%len(baseURLs)] + "/api/holds"}
	}
	type result struct {
		reply
		err     error
		session string
	}
	start := make(chan struct{})
	results := make(chan result, viewers)
	var ready sync.WaitGroup
	ready.Add(viewers)
	for _, a := range attempts {
		go func(a attempt) {
			ready.Done()
			<-start
			r, err := call(a.client, http.MethodPost, a.target, a.key, `{"seat_id":101}`)
			results <- result{reply: r, err: err, session: a.session}
		}(a)
	}
	ready.Wait()
	close(start)
	wins, conflicts := 0, 0
	winnerSession, winnerHold := "", ""
	for range viewers {
		result := <-results
		if result.err != nil {
			t.Errorf("request failed: %v", result.err)
			continue
		}
		switch result.status {
		case http.StatusCreated:
			wins++
			var h holdJSON
			decode(t, result.reply, &h)
			winnerSession, winnerHold = result.session, h.ID
		case http.StatusConflict:
			conflicts++
			expectStatus(t, result.reply, http.StatusConflict, "seat_unavailable")
		default:
			t.Errorf("unexpected response: %d %s", result.status, result.body)
		}
	}
	if wins != 1 || conflicts != 49 {
		t.Fatalf("winners=%d conflicts=%d; want exactly1 and49", wins, conflicts)
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE seat_id=101 AND (status='confirmed' OR (status='held' AND expires_at>clock_timestamp()))`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("SQL found %d active holds, want1", count)
	}
	var storedSession, storedHold string
	if err := f.pool.QueryRow(context.Background(), `SELECT session_id::text,id::text FROM holds WHERE seat_id=101 AND status IN ('held','confirmed')`).Scan(&storedSession, &storedHold); err != nil {
		t.Fatal(err)
	}
	if storedSession != winnerSession || storedHold != winnerHold {
		t.Fatalf("database winner differs from HTTP winner: %s/%s vs %s/%s", storedSession, storedHold, winnerSession, winnerHold)
	}
}

func TestConcurrentIdenticalCreateReturnsOneHold(t *testing.T) {
	f := newFixture(t, time.Minute)
	viewer, session := newViewer(t, f)
	key := booking.NewUUID()
	results := simultaneous(t, 2, func(int) (reply, error) {
		return call(viewer, "POST", f.server.URL+"/api/holds", key, `{"seat_id":101}`)
	})
	created, replayed := 0, 0
	var holds [2]holdJSON
	for i, r := range results {
		switch r.status {
		case http.StatusCreated:
			created++
		case http.StatusOK:
			replayed++
		default:
			t.Fatalf("unexpected duplicate response: %d %s", r.status, r.body)
		}
		decode(t, r, &holds[i])
	}
	if created != 1 || replayed != 1 || holds[0] != holds[1] {
		t.Fatalf("concurrent duplicate mismatch: status counts %d/%d, holds %+v", created, replayed, holds)
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE session_id=$1 AND create_key=$2`, session, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("same operation persisted %d rows", count)
	}
}

func TestConcurrentSameKeyDifferentSeatsCannotCreateTwoHolds(t *testing.T) {
	f := newFixture(t, time.Minute)
	viewer, session := newViewer(t, f)
	execSQL(t, f, `INSERT INTO event_seats(id,event_id,row_label,seat_no) VALUES(901,1,'C',1)`)
	key := booking.NewUUID()
	results := simultaneous(t, 2, func(i int) (reply, error) {
		seat := 101
		if i == 1 {
			seat = 901
		}
		return call(viewer, "POST", f.server.URL+"/api/holds", key, fmt.Sprintf(`{"seat_id":%d}`, seat))
	})
	created, rejected := 0, 0
	for _, r := range results {
		if r.status == http.StatusCreated {
			created++
		} else {
			expectStatus(t, r, http.StatusConflict, "idempotency_key_reused")
			rejected++
		}
	}
	if created != 1 || rejected != 1 {
		t.Fatalf("created=%d rejected=%d", created, rejected)
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE session_id=$1 AND create_key=$2`, session, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("same key persisted %d holds", count)
	}
}

func TestConcurrentConfirmationReturnsOneTicket(t *testing.T) {
	f := newFixture(t, time.Minute)
	viewer, _ := newViewer(t, f)
	h := createHold(t, f, viewer, booking.NewUUID(), 101, http.StatusCreated)
	results := simultaneous(t, 2, func(int) (reply, error) {
		return call(viewer, "POST", f.server.URL+"/api/holds/"+h.ID+"/confirm", "", "")
	})
	var tickets [2]ticketJSON
	for i, r := range results {
		expectStatus(t, r, http.StatusOK, "")
		decode(t, r, &tickets[i])
	}
	if tickets[0] != tickets[1] || !booking.ValidUUID(tickets[0].TicketID) {
		t.Fatalf("concurrent confirmations changed ticket: %+v", tickets)
	}
	var count int
	var stored string
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*),min(ticket_id::text) FROM holds WHERE seat_id=101 AND status='confirmed'`).Scan(&count, &stored); err != nil {
		t.Fatal(err)
	}
	if count != 1 || stored != tickets[0].TicketID {
		t.Fatalf("SQL ticket mismatch: count=%d ticket=%s", count, stored)
	}
}

func TestConfirmationWaitsPastDeadlineOnSeatLock(t *testing.T) {
	f := newFixture(t, 2*time.Second)
	viewer, _ := newViewer(t, f)
	h := createHold(t, f, viewer, booking.NewUUID(), 101, http.StatusCreated)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	blocker, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(context.Background())
	if _, err = blocker.Exec(ctx, `SELECT id FROM event_seats WHERE id=101 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		reply
		err error
	}
	result := make(chan answer, 1)
	go func() {
		r, err := call(viewer, "POST", f.server.URL+"/api/holds/"+h.ID+"/confirm", "", "")
		result <- answer{r, err}
	}()
	// Verify this request actually reached PostgreSQL and is waiting on the
	// seat lock before its deadline; sleeping alone would not prove that.
	for {
		var waiting bool
		if err = f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock' AND query ILIKE '%event_seats%')`, f.appName).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case r := <-result:
			t.Fatalf("confirmation did not wait for seat lock: %+v", r)
		case <-ctx.Done():
			t.Fatal("confirmation never blocked on seat lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var beforeDeadline bool
	if err = f.pool.QueryRow(ctx, `SELECT clock_timestamp() < $1::timestamptz`, h.ExpiresAt).Scan(&beforeDeadline); err != nil {
		t.Fatal(err)
	}
	if !beforeDeadline {
		t.Fatal("test setup failed to block request before its deadline")
	}
	for {
		var expired bool
		if err = f.pool.QueryRow(ctx, `SELECT clock_timestamp() >= $1::timestamptz`, h.ExpiresAt).Scan(&expired); err != nil {
			t.Fatal(err)
		}
		if expired {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err = blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-result:
		if r.err != nil {
			t.Fatal(r.err)
		}
		expectStatus(t, r.reply, http.StatusConflict, "hold_expired")
	case <-ctx.Done():
		t.Fatal("confirmation failed to finish after releasing lock")
	}
}

func simultaneous(t *testing.T, n int, fn func(int) (reply, error)) []reply {
	t.Helper()
	type outcome struct {
		reply
		err error
	}
	start := make(chan struct{})
	output := make(chan outcome, n)
	var ready sync.WaitGroup
	ready.Add(n)
	for i := range n {
		go func(i int) { ready.Done(); <-start; r, err := fn(i); output <- outcome{r, err} }(i)
	}
	ready.Wait()
	close(start)
	results := make([]reply, 0, n)
	var errors []string
	for range n {
		result := <-output
		if result.err != nil {
			errors = append(errors, result.err.Error())
		}
		results = append(results, result.reply)
	}
	if len(errors) > 0 {
		t.Fatal(strings.Join(errors, "; "))
	}
	return results
}
