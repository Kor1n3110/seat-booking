package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kor1n3110/seat-booking/internal/booking"
	"github.com/Kor1n3110/seat-booking/internal/httpapi"
	"github.com/Kor1n3110/seat-booking/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Each test owns a fresh schema in an explicitly supplied test database. No
// production rows are truncated, and separate go test processes cannot collide.
type fixture struct {
	pool    *pgxpool.Pool
	server  *httptest.Server
	handler http.Handler
	ttl     time.Duration
	appName string
}

func newFixture(t *testing.T, ttl time.Duration) *fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; real PostgreSQL integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "booking_test_" + strings.ReplaceAll(booking.NewUUID(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		t.Fatalf("create isolated test schema: %v", err)
	}
	var pool *pgxpool.Pool
	f := &fixture{ttl: ttl, appName: schema}
	t.Cleanup(func() {
		if f.server != nil {
			f.server.Close()
		}
		if pool != nil {
			pool.Close()
		}
		cleanupCtx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if _, err := admin.Exec(cleanupCtx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("cleanup isolated schema: %v", err)
		}
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.RuntimeParams["application_name"] = schema
	cfg.MaxConns = 64 // The contention tests must use multiple real connections.
	pool, err = pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.pool = pool
	if err = migrations.Apply(ctx, pool); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	f.restart()
	return f
}

func (f *fixture) restart() {
	if f.server != nil {
		f.server.Close()
	}
	f.handler = httpapi.New(booking.NewStore(f.pool, f.ttl))
	f.server = httptest.NewServer(f.handler)
}

type reply struct {
	status int
	body   []byte
}

func call(client *http.Client, method, target, key, body string) (reply, error) {
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, body: data}, err
}

func request(t *testing.T, client *http.Client, method, target, key, body string) reply {
	t.Helper()
	r, err := call(client, method, target, key, body)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func expectStatus(t *testing.T, r reply, status int, code string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("HTTP %d, want %d: %s", r.status, status, r.body)
	}
	if code != "" {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		decode(t, r, &e)
		if e.Error.Code != code {
			t.Fatalf("error code %q, want %q: %s", e.Error.Code, code, r.body)
		}
	}
}

func decode(t *testing.T, r reply, target any) {
	t.Helper()
	if err := json.Unmarshal(r.body, target); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func newViewer(t *testing.T, f *fixture) (*http.Client, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	r := request(t, client, http.MethodPost, f.server.URL+"/api/demo/session", "", "")
	expectStatus(t, r, http.StatusNoContent, "")
	u, _ := url.Parse(f.server.URL)
	for _, cookie := range jar.Cookies(u) {
		if cookie.Name == "demo_session" {
			return client, cookie.Value
		}
	}
	t.Fatal("POST /api/demo/session did not set demo_session")
	return nil, ""
}

type holdJSON struct {
	ID        string    `json:"hold_id"`
	SeatID    int64     `json:"seat_id"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type ticketJSON struct {
	HoldID   string `json:"hold_id"`
	SeatID   int64  `json:"seat_id"`
	TicketID string `json:"ticket_id"`
}

type seatJSON struct {
	SeatID    int64      `json:"seat_id"`
	Label     string     `json:"label"`
	Status    string     `json:"status"`
	Mine      bool       `json:"mine"`
	HoldID    *string    `json:"hold_id"`
	ExpiresAt *time.Time `json:"expires_at"`
	TicketID  *string    `json:"ticket_id"`
}

type eventJSON struct {
	ID         int64      `json:"event_id"`
	Title      string     `json:"title"`
	ServerTime time.Time  `json:"server_time"`
	Seats      []seatJSON `json:"seats"`
}

func createHold(t *testing.T, f *fixture, client *http.Client, key string, seat int64, status int) holdJSON {
	t.Helper()
	r := request(t, client, http.MethodPost, f.server.URL+"/api/holds", key, fmt.Sprintf(`{"seat_id":%d}`, seat))
	expectStatus(t, r, status, "")
	var h holdJSON
	decode(t, r, &h)
	if !booking.ValidUUID(h.ID) || h.SeatID != seat {
		t.Fatalf("invalid hold response: %s", r.body)
	}
	return h
}

func confirmHold(t *testing.T, f *fixture, client *http.Client, holdID string) ticketJSON {
	t.Helper()
	r := request(t, client, http.MethodPost, f.server.URL+"/api/holds/"+holdID+"/confirm", "", "")
	expectStatus(t, r, http.StatusOK, "")
	var ticket ticketJSON
	decode(t, r, &ticket)
	if ticket.HoldID != strings.ToLower(holdID) || !booking.ValidUUID(ticket.TicketID) {
		t.Fatalf("invalid ticket response: %s", r.body)
	}
	return ticket
}

func seats(t *testing.T, f *fixture, client *http.Client) eventJSON {
	t.Helper()
	r := request(t, client, http.MethodGet, f.server.URL+"/api/events/1/seats", "", "")
	expectStatus(t, r, http.StatusOK, "")
	var event eventJSON
	decode(t, r, &event)
	if event.ID != 1 || event.Title == "" || event.ServerTime.IsZero() {
		t.Fatalf("incomplete event response: %s", r.body)
	}
	return event
}

func a1(t *testing.T, event eventJSON) seatJSON {
	t.Helper()
	for _, seat := range event.Seats {
		if seat.Label == "A1" {
			return seat
		}
	}
	t.Fatal("A1 missing from seat map")
	return seatJSON{}
}

func execSQL(t *testing.T, f *fixture, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.pool.Exec(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func expire(t *testing.T, f *fixture, id string) {
	t.Helper()
	// Keep created_at < expires_at even with a very short configured TTL.
	execSQL(t, f, `UPDATE holds SET created_at=clock_timestamp()-interval '10 minutes', expires_at=clock_timestamp()-interval '1 minute' WHERE id=$1`, id)
}

func TestHoldRestorePrivacyAndTicketAcrossRestart(t *testing.T) {
	f := newFixture(t, 5*time.Minute)
	owner, sessionID := newViewer(t, f)
	other, _ := newViewer(t, f)
	h := createHold(t, f, owner, booking.NewUUID(), 101, http.StatusCreated)
	if h.Status != "held" || h.ExpiresAt.Sub(h.CreatedAt) != 5*time.Minute {
		t.Fatalf("incorrect hold lifecycle: %+v", h)
	}

	ownSeat := a1(t, seats(t, f, owner))
	if !ownSeat.Mine || ownSeat.HoldID == nil || *ownSeat.HoldID != h.ID || ownSeat.ExpiresAt == nil || !ownSeat.ExpiresAt.Equal(h.ExpiresAt) {
		t.Fatalf("own hold not restored: %+v", ownSeat)
	}
	for _, client := range []*http.Client{other, http.DefaultClient} {
		seat := a1(t, seats(t, f, client))
		if seat.Status != "held" || seat.Mine || seat.HoldID != nil || seat.ExpiresAt != nil || seat.TicketID != nil {
			t.Fatalf("private hold details leaked: %+v", seat)
		}
	}
	r := request(t, other, http.MethodPost, f.server.URL+"/api/holds", booking.NewUUID(), `{"seat_id":101}`)
	expectStatus(t, r, http.StatusConflict, "seat_unavailable")
	r = request(t, other, http.MethodPost, f.server.URL+"/api/holds/"+h.ID+"/confirm", "", "")
	expectStatus(t, r, http.StatusNotFound, "not_found")
	missing := request(t, other, http.MethodPost, f.server.URL+"/api/holds/"+booking.NewUUID()+"/confirm", "", "")
	expectStatus(t, missing, http.StatusNotFound, "not_found")
	if !bytes.Equal(r.body, missing.body) {
		t.Fatal("foreign and absent hold responses differ")
	}

	// Reconstruct the application with the same database and browser cookie.
	f.restart()
	r = request(t, owner, http.MethodPost, f.server.URL+"/api/demo/session", "", "")
	expectStatus(t, r, http.StatusNoContent, "")
	u, _ := url.Parse(f.server.URL)
	if owner.Jar.Cookies(u)[0].Value != sessionID {
		t.Fatal("restart changed persistent demo session")
	}
	ownSeat = a1(t, seats(t, f, owner))
	if ownSeat.HoldID == nil || *ownSeat.HoldID != h.ID || ownSeat.ExpiresAt == nil || !ownSeat.ExpiresAt.Equal(h.ExpiresAt) {
		t.Fatal("restart changed hold or deadline")
	}
	first := confirmHold(t, f, owner, h.ID)
	expire(t, f, h.ID)
	f.restart()
	second := confirmHold(t, f, owner, strings.ToUpper(h.ID))
	if first != second {
		t.Fatalf("repeat confirmation changed ticket: %+v vs %+v", first, second)
	}
	ownSeat = a1(t, seats(t, f, owner))
	if ownSeat.Status != "confirmed" || !ownSeat.Mine || ownSeat.TicketID == nil || *ownSeat.TicketID != first.TicketID || ownSeat.HoldID != nil || ownSeat.ExpiresAt != nil {
		t.Fatalf("own ticket not restored: %+v", ownSeat)
	}
	foreignSeat := a1(t, seats(t, f, other))
	if foreignSeat.Mine || foreignSeat.TicketID != nil || foreignSeat.HoldID != nil || foreignSeat.Status != "confirmed" {
		t.Fatalf("ticket privacy violation: %+v", foreignSeat)
	}
}

func TestExpiredHeldCanBeReplacedAndOldOwnerCannotConfirm(t *testing.T) {
	f := newFixture(t, time.Minute)
	first, _ := newViewer(t, f)
	second, _ := newViewer(t, f)
	key := booking.NewUUID()
	old := createHold(t, f, first, key, 101, http.StatusCreated)
	expire(t, f, old.ID)
	var stored string
	if err := f.pool.QueryRow(context.Background(), `SELECT status FROM holds WHERE id=$1`, old.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "held" {
		t.Fatal("fixture must preserve stale held status")
	}
	seat := a1(t, seats(t, f, first))
	if seat.Status != "available" || seat.Mine || seat.HoldID != nil || seat.ExpiresAt != nil {
		t.Fatalf("logically expired hold blocks map: %+v", seat)
	}
	fresh := createHold(t, f, second, booking.NewUUID(), 101, http.StatusCreated)
	r := request(t, first, http.MethodPost, f.server.URL+"/api/holds/"+old.ID+"/confirm", "", "")
	expectStatus(t, r, http.StatusConflict, "hold_expired")
	confirmHold(t, f, second, fresh.ID)
	replay := createHold(t, f, first, key, 101, http.StatusOK)
	if replay.ID != old.ID || replay.Status != "expired" {
		t.Fatalf("old key revived an expired hold: %+v", replay)
	}
	var active int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE seat_id=101 AND status IN ('held','confirmed')`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active holds=%d, want1", active)
	}
}

func TestCreateIdempotencyScopeAndErrorDoesNotConsumeKey(t *testing.T) {
	f := newFixture(t, time.Minute)
	first, _ := newViewer(t, f)
	second, _ := newViewer(t, f)
	execSQL(t, f, `INSERT INTO event_seats(id,event_id,row_label,seat_no) VALUES(901,1,'C',1),(902,1,'C',2)`)
	key := booking.NewUUID()
	h := createHold(t, f, first, key, 101, http.StatusCreated)
	repeat := createHold(t, f, first, key, 101, http.StatusOK)
	if h != repeat {
		t.Fatalf("replay changed original result: %+v vs %+v", h, repeat)
	}
	r := request(t, first, http.MethodPost, f.server.URL+"/api/holds", key, `{"seat_id":901}`)
	expectStatus(t, r, http.StatusConflict, "idempotency_key_reused")
	// Same UUID in a different session is an independent operation.
	independent := createHold(t, f, second, key, 901, http.StatusCreated)
	if independent.ID == h.ID {
		t.Fatal("keys were scoped globally instead of per session")
	}
	newKey := booking.NewUUID()
	r = request(t, first, http.MethodPost, f.server.URL+"/api/holds", newKey, `{"seat_id":101}`)
	expectStatus(t, r, http.StatusConflict, "seat_unavailable")
	createHold(t, f, first, newKey, 902, http.StatusCreated)
	expire(t, f, h.ID)
	repeat = createHold(t, f, first, key, 101, http.StatusOK)
	if repeat.ID != h.ID || repeat.Status != "expired" {
		t.Fatalf("expired replay incorrect: %+v", repeat)
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT created_at,expires_at FROM holds WHERE id=$1`, h.ID).Scan(&h.CreatedAt, &h.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if !repeat.CreatedAt.Equal(h.CreatedAt) || !repeat.ExpiresAt.Equal(h.ExpiresAt) {
		t.Fatal("replay did not preserve stored timestamps")
	}
	createHold(t, f, first, booking.NewUUID(), 101, http.StatusCreated)
}

func TestInvalidRequestsDoNotCreateHolds(t *testing.T) {
	f := newFixture(t, time.Minute)
	viewer, _ := newViewer(t, f)
	var before int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, method, path, key, body string
		anonymous                     bool
		status                        int
		code                          string
	}{
		{"invalid JSON", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":`, false, 400, "invalid_request"},
		{"missing key", "POST", "/api/holds", "", `{"seat_id":101}`, false, 400, "invalid_request"},
		{"missing session", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":101}`, true, 401, "session_required"},
		{"unknown seat", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":999999}`, false, 404, "not_found"},
		{"zero seat", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":0}`, false, 400, "invalid_request"},
		{"negative seat", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":-1}`, false, 400, "invalid_request"},
		{"fractional seat", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":1.5}`, false, 400, "invalid_request"},
		{"extra JSON value", "POST", "/api/holds", booking.NewUUID(), `{"seat_id":101}{}`, false, 400, "invalid_request"},
		{"invalid key", "POST", "/api/holds", "not-a-uuid", `{"seat_id":101}`, false, 400, "invalid_request"},
		{"unknown event", "GET", "/api/events/99999/seats", "", "", true, 404, "not_found"},
		{"invalid event", "GET", "/api/events/nope/seats", "", "", true, 400, "invalid_request"},
		{"invalid hold", "POST", "/api/holds/nope/confirm", "", "", false, 400, "invalid_request"},
		{"confirm needs session", "POST", "/api/holds/" + booking.NewUUID() + "/confirm", "", "", true, 401, "session_required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := viewer
			if tc.anonymous {
				client = &http.Client{Timeout: 5 * time.Second}
			}
			r := request(t, client, tc.method, f.server.URL+tc.path, tc.key, tc.body)
			expectStatus(t, r, tc.status, tc.code)
		})
	}
	var after int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("bad requests changed hold count %d -> %d", before, after)
	}
}

func TestLostCreateResponseReplaysCommittedHold(t *testing.T) {
	f := newFixture(t, time.Minute)
	f.server.Close()
	var drop atomic.Bool
	drop.Store(true)
	committed := make(chan reply, 1)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/holds" && drop.CompareAndSwap(true, false) {
			recorder := httptest.NewRecorder()
			f.handler.ServeHTTP(recorder, r) // Commit succeeds before disconnect.
			committed <- reply{status: recorder.Code, body: recorder.Body.Bytes()}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	viewer, sessionID := newViewer(t, f)
	key := booking.NewUUID()
	// net/http can transparently replay a request with Idempotency-Key on a
	// reused connection. Use a fresh connection so this test observes the lost
	// reply before explicitly retrying it, rather than testing transport retries.
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	viewer.Transport = transport
	if _, err := call(viewer, "POST", f.server.URL+"/api/holds", key, `{"seat_id":101}`); err == nil {
		t.Fatal("simulated disconnected response unexpectedly reached client")
	}
	original := <-committed
	expectStatus(t, original, http.StatusCreated, "")
	var saved holdJSON
	decode(t, original, &saved)
	replayed := createHold(t, f, viewer, key, 101, http.StatusOK)
	if replayed != saved {
		t.Fatalf("lost response retry changed result: %+v vs %+v", replayed, saved)
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE session_id=$1 AND create_key=$2`, sessionID, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("committed operation has %d rows", count)
	}
}

func TestRolledBackCreateLeavesIdempotencyKeyFree(t *testing.T) {
	f := newFixture(t, time.Minute)
	viewer, sessionID := newViewer(t, f)
	key := booking.NewUUID()
	// AFTER INSERT deliberately fails before COMMIT; both the hold and its
	// idempotency key must roll back. The trigger exists only in this schema.
	execSQL(t, f, `CREATE FUNCTION reject_test_hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced pre-commit failure'; RETURN NEW; END $$`)
	execSQL(t, f, `CREATE TRIGGER reject_test_hold AFTER INSERT ON holds FOR EACH ROW EXECUTE FUNCTION reject_test_hold()`)
	r := request(t, viewer, "POST", f.server.URL+"/api/holds", key, `{"seat_id":101}`)
	if r.status < 500 {
		t.Fatalf("injected database failure should fail request, got %d: %s", r.status, r.body)
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE session_id=$1 AND create_key=$2`, sessionID, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed operation persisted a hold or idempotency key")
	}
	execSQL(t, f, `DROP TRIGGER reject_test_hold ON holds`)
	execSQL(t, f, `DROP FUNCTION reject_test_hold()`)
	createHold(t, f, viewer, key, 101, http.StatusCreated)
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE session_id=$1 AND create_key=$2`, sessionID, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("retry after rollback created %d holds", count)
	}
}

func TestMigrationsDoNotReseedAfterRestart(t *testing.T) {
	f := newFixture(t, time.Minute)
	viewer, _ := newViewer(t, f)
	h := createHold(t, f, viewer, booking.NewUUID(), 101, http.StatusCreated)
	ticket := confirmHold(t, f, viewer, h.ID)
	if err := migrations.Apply(context.Background(), f.pool); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if again := confirmHold(t, f, viewer, h.ID); again != ticket {
		t.Fatal("migration/application restart replaced ticket")
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 6 {
		t.Fatalf("demo migration duplicated data: %d holds", count)
	}
}
