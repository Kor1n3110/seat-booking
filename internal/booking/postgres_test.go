package booking_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Kor1n3110/seat-booking/internal/booking"
	"github.com/Kor1n3110/seat-booking/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func database(t *testing.T) (*pgxpool.Pool, *booking.Store) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := "booking_" + strings.ReplaceAll(booking.NewUUID(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, err := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
		if err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := migrations.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool, booking.NewStore(pool, 5*time.Minute)
}

func TestPostgresRecoveryAndPrivacy(t *testing.T) {
	pool, store := database(t)
	ctx := context.Background()
	owner, err := store.EnsureSession(ctx, "invalid")
	if err != nil {
		t.Fatal(err)
	}
	if !booking.ValidUUID(owner) {
		t.Fatalf("not a UUID: %q", owner)
	}
	reused, err := store.EnsureSession(ctx, strings.ToUpper(owner))
	if err != nil || reused != owner {
		t.Fatalf("session not reused: %q %v", reused, err)
	}
	hold, created, err := store.CreateHold(ctx, owner, booking.NewUUID(), 101)
	if err != nil || !created {
		t.Fatalf("create: %v, %v", created, err)
	}
	for _, viewer := range []string{"", booking.NewUUID()} {
		event, err := store.GetSeats(ctx, 1, viewer)
		if err != nil {
			t.Fatal(err)
		}
		if len(event.Seats) != 6 {
			t.Fatalf("seats: %d", len(event.Seats))
		}
		seat := event.Seats[0]
		if seat.Label != "A1" || seat.Status != booking.Held || seat.Mine || seat.HoldID != "" || seat.ExpiresAt != nil || seat.TicketID != "" {
			t.Fatalf("private data leaked: %+v", seat)
		}
	}
	// Applying startup migrations again and making a fresh Store models a
	// process restart: neither data nor ownership is local to the Go process.
	if err := migrations.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	restarted := booking.NewStore(pool, 5*time.Minute)
	event, err := restarted.GetSeats(ctx, 1, owner)
	if err != nil {
		t.Fatal(err)
	}
	seat := event.Seats[0]
	if !seat.Mine || seat.HoldID != hold.HoldID || seat.ExpiresAt == nil || !seat.ExpiresAt.Equal(hold.ExpiresAt) {
		t.Fatalf("hold changed after restart: %+v", seat)
	}
	ticket, err := restarted.Confirm(ctx, owner, hold.HoldID)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	third := booking.NewStore(pool, 5*time.Minute)
	event, err = third.GetSeats(ctx, 1, owner)
	if err != nil {
		t.Fatal(err)
	}
	seat = event.Seats[0]
	if seat.Status != booking.Confirmed || !seat.Mine || seat.TicketID != ticket.TicketID || seat.HoldID != "" || seat.ExpiresAt != nil {
		t.Fatalf("ticket not restored: %+v", seat)
	}
}

func TestPostgresConstraintsProtectSeatAndHistory(t *testing.T) {
	pool, store := database(t)
	ctx := context.Background()
	session, err := store.EnsureSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	key := booking.NewUUID()
	if _, _, err := store.CreateHold(ctx, session, key, 101); err != nil {
		t.Fatal(err)
	}
	insert := func(seat int64, createKey, status string, ttl time.Duration, confirmed any, ticket any) error {
		_, err := pool.Exec(ctx, `INSERT INTO holds(id,seat_id,session_id,create_key,status,created_at,expires_at,confirmed_at,ticket_id)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, booking.NewUUID(), seat, session, createKey, status,
			time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(ttl), confirmed, ticket)
		return err
	}
	cases := []struct {
		name, wantCode string
		run            func() error
	}{
		{"one active hold", "23505", func() error { return insert(101, booking.NewUUID(), "held", time.Minute, nil, nil) }},
		{"retained create key", "23505", func() error { return insert(101, key, "expired", time.Minute, nil, nil) }},
		{"positive TTL", "23514", func() error { return insert(101, booking.NewUUID(), "expired", 0, nil, nil) }},
		{"confirmed requires ticket", "23514", func() error { return insert(101, booking.NewUUID(), "confirmed", time.Minute, nil, nil) }},
		{"expired cannot have ticket", "23514", func() error { return insert(101, booking.NewUUID(), "expired", time.Minute, nil, booking.NewUUID()) }},
		{"known state only", "23514", func() error { return insert(101, booking.NewUUID(), "mystery", time.Minute, nil, nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pgErr *pgconn.PgError
			if err := tc.run(); !errors.As(err, &pgErr) || pgErr.Code != tc.wantCode {
				t.Fatalf("got %v; want SQLSTATE %s", err, tc.wantCode)
			}
		})
	}
	for i := 0; i < 3; i++ {
		if err := insert(101, booking.NewUUID(), "expired", time.Minute, nil, nil); err != nil {
			t.Fatalf("expired history rejected: %v", err)
		}
	}
}

func TestPostgresLogicallyExpiredHoldReplacedImmediately(t *testing.T) {
	pool, store := database(t)
	ctx := context.Background()
	a, err := store.EnsureSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.EnsureSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := store.CreateHold(ctx, a, booking.NewUUID(), 101)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE holds SET created_at=clock_timestamp()-interval '10 minutes',
		expires_at=clock_timestamp()-interval '5 minutes' WHERE id=$1`, old.HoldID); err != nil {
		t.Fatal(err)
	}
	event, err := store.GetSeats(ctx, 1, a)
	if err != nil {
		t.Fatal(err)
	}
	if event.Seats[0].Status != booking.Available || event.Seats[0].Mine {
		t.Fatalf("expired hold not available: %+v", event.Seats[0])
	}
	current, created, err := store.CreateHold(ctx, b, booking.NewUUID(), 101)
	if err != nil || !created {
		t.Fatalf("replacement: %v %v", created, err)
	}
	if _, err := store.Confirm(ctx, a, old.HoldID); !errors.Is(err, booking.ErrHoldExpired) {
		t.Fatalf("old confirmation: %v", err)
	}
	if _, err := store.Confirm(ctx, b, current.HoldID); err != nil {
		t.Fatalf("new owner lost seat: %v", err)
	}
}
