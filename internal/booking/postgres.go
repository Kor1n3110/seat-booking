package booking

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool *pgxpool.Pool
	ttl  time.Duration
}

func NewStore(pool *pgxpool.Pool, ttl time.Duration) *Store {
	if ttl < time.Microsecond {
		panic("booking: hold TTL must be at least one microsecond")
	}
	return &Store{pool: pool, ttl: ttl.Truncate(time.Microsecond)}
}

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// EnsureSession reuses a persisted, random bearer identifier. An invalid or
// unknown cookie creates a new session; session state is never kept in Go memory.
func (s *Store) EnsureSession(ctx context.Context, candidate string) (string, error) {
	if ValidUUID(candidate) {
		var id string
		err := s.pool.QueryRow(ctx, "SELECT id::text FROM demo_sessions WHERE id=$1", candidate).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	id := NewUUID()
	_, err := s.pool.Exec(ctx, "INSERT INTO demo_sessions(id) VALUES($1)", id)
	return id, err
}

// SeatsQuery is a single statement: every seat is read from one MVCC snapshot,
// and every expiry comparison uses the same materialized database timestamp.
// $1 is the event ID; $2 is the viewer's UUID or NULL for an anonymous read.
const SeatsQuery = `
WITH moment AS MATERIALIZED (SELECT clock_timestamp() AS server_time)
SELECT e.id, e.title, moment.server_time,
       s.id, s.row_label || s.seat_no::text AS label,
       COALESCE(h.status, 'available') AS status,
       COALESCE(h.session_id = $2::uuid, false) AS mine,
       CASE WHEN h.session_id = $2::uuid AND h.status = 'held' THEN h.id::text END AS hold_id,
       CASE WHEN h.session_id = $2::uuid AND h.status = 'held' THEN h.expires_at END AS expires_at,
       CASE WHEN h.session_id = $2::uuid AND h.status = 'confirmed' THEN h.ticket_id::text END AS ticket_id
FROM events e
CROSS JOIN moment
LEFT JOIN event_seats s ON s.event_id = e.id
LEFT JOIN holds h ON h.seat_id = s.id
    AND h.status IN ('held', 'confirmed')
    AND (h.status = 'confirmed' OR h.expires_at > moment.server_time)
WHERE e.id = $1
ORDER BY s.row_label, s.seat_no`

func (s *Store) GetSeats(ctx context.Context, eventID int64, sessionID string) (Event, error) {
	var viewer any
	if ValidUUID(sessionID) {
		viewer = sessionID
	}
	rows, err := s.pool.Query(ctx, SeatsQuery, eventID, viewer)
	if err != nil {
		return Event{}, err
	}
	defer rows.Close()
	event := Event{Seats: make([]SeatView, 0)}
	found := false
	for rows.Next() {
		var id *int64
		var label, holdID, ticketID *string
		var expiresAt *time.Time
		var status Status
		var mine bool
		if err := rows.Scan(&event.EventID, &event.Title, &event.ServerTime,
			&id, &label, &status, &mine, &holdID, &expiresAt, &ticketID); err != nil {
			return Event{}, err
		}
		found = true
		if id == nil {
			continue
		}
		seat := SeatView{SeatID: *id, Label: *label, Status: status, Mine: mine}
		if holdID != nil {
			seat.HoldID = *holdID
		}
		if expiresAt != nil {
			utc := expiresAt.UTC()
			seat.ExpiresAt = &utc
		}
		if ticketID != nil {
			seat.TicketID = *ticketID
		}
		event.Seats = append(event.Seats, seat)
	}
	if err := rows.Err(); err != nil {
		return Event{}, err
	}
	if !found {
		return Event{}, ErrNotFound
	}
	event.ServerTime = event.ServerTime.UTC()
	return event, nil
}

// Every mutation locks session, then permanent seat row. Serializing a session
// first also makes simultaneous reuse of a key for different seats unambiguous.
func lockSession(ctx context.Context, tx pgx.Tx, sessionID string) error {
	if !ValidUUID(sessionID) {
		return ErrSessionRequired
	}
	var id string
	err := tx.QueryRow(ctx, "SELECT id::text FROM demo_sessions WHERE id=$1 FOR UPDATE", sessionID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSessionRequired
	}
	return err
}

func lockSeat(ctx context.Context, tx pgx.Tx, seatID int64) error {
	var id int64
	err := tx.QueryRow(ctx, "SELECT id FROM event_seats WHERE id=$1 FOR UPDATE", seatID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func dbNow(ctx context.Context, tx pgx.Tx) (time.Time, error) {
	var now time.Time
	err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now)
	return now.UTC(), err
}

func scanHold(row pgx.Row) (Hold, error) {
	var h Hold
	err := row.Scan(&h.HoldID, &h.SeatID, &h.Status, &h.CreatedAt, &h.ExpiresAt)
	h.CreatedAt, h.ExpiresAt = h.CreatedAt.UTC(), h.ExpiresAt.UTC()
	return h, err
}

const holdColumns = "id::text, seat_id, status, created_at, expires_at"

// CreateHold returns created=false for a successful idempotent replay, including
// a replay of an expired or confirmed hold. Failed operations never claim keys.
func (s *Store) CreateHold(ctx context.Context, sessionID, key string, seatID int64) (Hold, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Hold{}, false, err
	}
	defer tx.Rollback(context.Background())
	if err = lockSession(ctx, tx, sessionID); err != nil {
		return Hold{}, false, err
	}
	previous, err := scanHold(tx.QueryRow(ctx, "SELECT "+holdColumns+" FROM holds WHERE session_id=$1 AND create_key=$2", sessionID, key))
	if err == nil {
		if previous.SeatID != seatID {
			return Hold{}, false, ErrKeyReused
		}
		previous.ServerTime, err = dbNow(ctx, tx)
		if err != nil {
			return Hold{}, false, err
		}
		if previous.Status == Held && !previous.ServerTime.Before(previous.ExpiresAt) {
			previous.Status = Expired
		}
		// No writes on replay. Commit still checks that the transaction completed.
		if err = tx.Commit(ctx); err != nil {
			return Hold{}, false, err
		}
		return previous, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, false, err
	}
	if err = lockSeat(ctx, tx, seatID); err != nil {
		return Hold{}, false, err
	}
	// A distinct statement AFTER FOR UPDATE is essential: now()/statement start
	// time would incorrectly extend a reservation while waiting for the lock.
	now, err := dbNow(ctx, tx)
	if err != nil {
		return Hold{}, false, err
	}
	active, err := scanHold(tx.QueryRow(ctx, "SELECT "+holdColumns+" FROM holds WHERE seat_id=$1 AND status IN ('held','confirmed')", seatID))
	if err == nil {
		if !(Seat{Status: active.Status, ExpiresAt: active.ExpiresAt}).AvailableAt(now) {
			return Hold{}, false, ErrSeatUnavailable
		}
		if _, err = tx.Exec(ctx, "UPDATE holds SET status='expired' WHERE id=$1", active.HoldID); err != nil {
			return Hold{}, false, err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, false, err
	}
	hold := Hold{HoldID: NewUUID(), SeatID: seatID, Status: Held, CreatedAt: now, ExpiresAt: now.Add(s.ttl), ServerTime: now}
	_, err = tx.Exec(ctx, `INSERT INTO holds(id,seat_id,session_id,create_key,status,created_at,expires_at)
		VALUES($1,$2,$3,$4,'held',$5,$6)`, hold.HoldID, seatID, sessionID, key, hold.CreatedAt, hold.ExpiresAt)
	if err != nil {
		return Hold{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Hold{}, false, err
	}
	return hold, true, nil
}

func (s *Store) Confirm(ctx context.Context, sessionID, holdID string) (Ticket, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Ticket{}, err
	}
	defer tx.Rollback(context.Background())
	if err = lockSession(ctx, tx, sessionID); err != nil {
		return Ticket{}, err
	}
	// Resolve only the immutable seat ID. State is re-read after locking the seat.
	var seatID int64
	err = tx.QueryRow(ctx, "SELECT id::text, seat_id FROM holds WHERE id=$1 AND session_id=$2", holdID, sessionID).Scan(&holdID, &seatID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	if err != nil {
		return Ticket{}, err
	}
	if err = lockSeat(ctx, tx, seatID); err != nil {
		return Ticket{}, err
	}
	now, err := dbNow(ctx, tx)
	if err != nil {
		return Ticket{}, err
	}
	var status Status
	var expiry time.Time
	var ticketID *string
	err = tx.QueryRow(ctx, "SELECT status,expires_at,ticket_id::text FROM holds WHERE id=$1 AND session_id=$2", holdID, sessionID).Scan(&status, &expiry, &ticketID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	if err != nil {
		return Ticket{}, err
	}
	if status == Confirmed {
		if err = tx.Commit(ctx); err != nil {
			return Ticket{}, err
		}
		return Ticket{HoldID: holdID, SeatID: seatID, TicketID: *ticketID}, nil
	}
	if status == Expired || !now.Before(expiry) {
		// Update only this historical hold, never whichever row now owns the seat.
		if _, err = tx.Exec(ctx, "UPDATE holds SET status='expired' WHERE id=$1 AND status='held'", holdID); err != nil {
			return Ticket{}, err
		}
		if err = tx.Commit(ctx); err != nil {
			return Ticket{}, err
		}
		return Ticket{}, ErrHoldExpired
	}
	ticket := Ticket{HoldID: holdID, SeatID: seatID, TicketID: NewUUID()}
	if _, err = tx.Exec(ctx, "UPDATE holds SET status='confirmed',confirmed_at=$2,ticket_id=$3 WHERE id=$1", holdID, now, ticket.TicketID); err != nil {
		return Ticket{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Ticket{}, err
	}
	return ticket, nil
}
