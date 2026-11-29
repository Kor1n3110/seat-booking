package booking

import (
	"testing"
	"time"
)

func TestSeatAvailableAt(t *testing.T) {
	deadline := time.Date(2026, 11, 29, 10, 5, 0, 0, time.UTC)
	tests := []struct {
		name string
		seat Seat
		now  time.Time
		want bool
	}{
		{"available", Seat{Status: Available}, deadline.Add(-5 * time.Minute), true},
		{"held before deadline", Seat{Held, deadline}, deadline.Add(-time.Second), false},
		{"held at deadline", Seat{Held, deadline}, deadline, true},
		{"held after deadline", Seat{Held, deadline}, deadline.Add(time.Second), true},
		{"ticket after original deadline", Seat{Confirmed, deadline}, deadline.Add(time.Second), false},
		{"expired history", Seat{Expired, deadline}, deadline.Add(time.Second), true},
		{"unknown state fails closed", Seat{Status: "unknown"}, deadline, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.seat.AvailableAt(tt.now); got != tt.want {
				t.Fatalf("AvailableAt(%s) = %v, want %v", tt.now, got, tt.want)
			}
		})
	}
}
