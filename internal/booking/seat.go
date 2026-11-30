// Package booking implements the rules for a timed seat reservation.
package booking

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

type Status string

const (
	Available Status = "available"
	Held      Status = "held"
	Expired   Status = "expired"
	Confirmed Status = "confirmed"
)

// Seat represents public availability. Historical holds use Expired, but an
// expired hold is projected onto the seat as Available by the read query.
type Seat struct {
	Status    Status
	ExpiresAt time.Time
}

// AvailableAt deliberately accepts its clock from the caller. At the exact
// deadline an unconfirmed reservation has already ended; a ticket never expires.
func (s Seat) AvailableAt(now time.Time) bool {
	switch s.Status {
	case Available, Expired:
		return true
	case Held:
		return !now.Before(s.ExpiresAt)
	default:
		return false
	}
}

var (
	ErrNotFound        = errors.New("not_found")
	ErrSessionRequired = errors.New("session_required")
	ErrSeatUnavailable = errors.New("seat_unavailable")
	ErrHoldExpired     = errors.New("hold_expired")
	ErrKeyReused       = errors.New("idempotency_key_reused")
)

type Event struct {
	EventID    int64      `json:"event_id"`
	Title      string     `json:"title"`
	ServerTime time.Time  `json:"server_time"`
	Seats      []SeatView `json:"seats"`
}

type SeatView struct {
	SeatID    int64      `json:"seat_id"`
	Label     string     `json:"label"`
	Status    Status     `json:"status"`
	Mine      bool       `json:"mine"`
	HoldID    string     `json:"hold_id,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	TicketID  string     `json:"ticket_id,omitempty"`
}

type Hold struct {
	HoldID     string    `json:"hold_id"`
	SeatID     int64     `json:"seat_id"`
	Status     Status    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	ServerTime time.Time `json:"server_time"`
}

type Ticket struct {
	HoldID   string `json:"hold_id"`
	SeatID   int64  `json:"seat_id"`
	TicketID string `json:"ticket_id"`
}

// ValidUUID accepts the canonical, hyphenated UUID representation. Both letter
// cases are allowed, and PostgreSQL canonicalizes identifiers on storage.
func ValidUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	bytes, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	return err == nil && len(bytes) == 16
}

// NewUUID creates a cryptographically random RFC 4122 version 4 identifier.
// A failed system entropy source is unrecoverable for anonymous authentication.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("booking: system random source failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}
