package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Kor1n3110/seat-booking/internal/booking"
)

const testSession = "ab94214e-ea40-4dd8-a7da-ed3888662e4e"
const testKey = "32179099-e72b-4388-a855-be9ecb03cf92"
const testHold = "2c862f61-ecb2-4b78-8408-0dc28339d38a"

type stubBackend struct {
	err           error
	called        bool
	created       bool
	sessionPassed string
	seatPassed    int64
}

func (s *stubBackend) EnsureSession(_ context.Context, candidate string) (string, error) {
	s.sessionPassed = candidate
	return testSession, s.err
}

func (s *stubBackend) GetSeats(_ context.Context, id int64, session string) (booking.Event, error) {
	s.called = true
	s.sessionPassed = session
	return booking.Event{EventID: id, Seats: []booking.SeatView{}}, s.err
}

func (s *stubBackend) CreateHold(_ context.Context, session, key string, seatID int64) (booking.Hold, bool, error) {
	s.called = true
	s.sessionPassed = session
	s.seatPassed = seatID
	return booking.Hold{HoldID: testHold, SeatID: seatID, Status: "held"}, s.created, s.err
}

func (s *stubBackend) Confirm(_ context.Context, session, holdID string) (booking.Ticket, error) {
	s.called = true
	s.sessionPassed = session
	return booking.Ticket{HoldID: holdID, SeatID: 101, TicketID: "859ae77a-b5ea-42f7-86fc-aea6da106d89"}, s.err
}

func (s *stubBackend) Ping(context.Context) error { return s.err }

func TestCreateRejectsMalformedRequestsBeforeStore(t *testing.T) {
	cases := []struct {
		name, body, key, session string
		status                   int
		code                     string
	}{
		{"invalid JSON", `{`, testKey, testSession, 400, "invalid_request"},
		{"unknown field", `{"seat_id":101,"session_id":"other"}`, testKey, testSession, 400, "invalid_request"},
		{"trailing JSON", `{"seat_id":101}{}`, testKey, testSession, 400, "invalid_request"},
		{"missing key", `{"seat_id":101}`, "", testSession, 400, "invalid_request"},
		{"bad key", `{"seat_id":101}`, "not-a-uuid", testSession, 400, "invalid_request"},
		{"UUID with extra separators", `{"seat_id":101}`, "32179099-e72b-4388-a855-be9ecb03cf--", testSession, 400, "invalid_request"},
		{"missing session", `{"seat_id":101}`, testKey, "", 401, "session_required"},
		{"bad session", `{"seat_id":101}`, testKey, "not-a-session", 401, "session_required"},
		{"zero ID", `{"seat_id":0}`, testKey, testSession, 400, "invalid_request"},
		{"negative ID", `{"seat_id":-1}`, testKey, testSession, 400, "invalid_request"},
		{"fractional ID", `{"seat_id":1.5}`, testKey, testSession, 400, "invalid_request"},
		{"string ID", `{"seat_id":"101"}`, testKey, testSession, 400, "invalid_request"},
		{"null body", `null`, testKey, testSession, 400, "invalid_request"},
		{"oversized body", `{"seat_id":101}` + strings.Repeat(" ", 4096), testKey, testSession, 400, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubBackend{}
			req := httptest.NewRequest(http.MethodPost, "/api/holds", strings.NewReader(tc.body))
			if tc.key != "" {
				req.Header.Set("Idempotency-Key", tc.key)
			}
			if tc.session != "" {
				req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tc.session})
			}
			result := httptest.NewRecorder()
			New(store).ServeHTTP(result, req)
			assertError(t, result, tc.status, tc.code)
			if store.called {
				t.Fatal("invalid input reached booking store")
			}
		})
	}
}

func TestCreateResponseStatusAndSessionOwnership(t *testing.T) {
	for _, created := range []bool{true, false} {
		store := &stubBackend{created: created}
		req := authenticatedRequest(http.MethodPost, "/api/holds", `{"seat_id":101}`)
		req.Header.Set("Idempotency-Key", testKey)
		result := httptest.NewRecorder()
		New(store).ServeHTTP(result, req)
		want := http.StatusOK
		if created {
			want = http.StatusCreated
		}
		if result.Code != want || store.sessionPassed != testSession || store.seatPassed != 101 {
			t.Fatalf("status=%d session=%q seat=%d", result.Code, store.sessionPassed, store.seatPassed)
		}
		var hold booking.Hold
		if err := json.Unmarshal(result.Body.Bytes(), &hold); err != nil || hold.HoldID != testHold {
			t.Fatalf("unexpected response: %s (%v)", result.Body, err)
		}
	}
}

func TestStoreErrorsUseStableCodes(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{booking.ErrNotFound, 404, "not_found"},
		{booking.ErrSessionRequired, 401, "session_required"},
		{booking.ErrSeatUnavailable, 409, "seat_unavailable"},
		{booking.ErrHoldExpired, 409, "hold_expired"},
		{booking.ErrKeyReused, 409, "idempotency_key_reused"},
		{errors.New("private database connection information"), 503, "temporarily_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			req := authenticatedRequest(http.MethodPost, "/api/holds", `{"seat_id":101}`)
			req.Header.Set("Idempotency-Key", testKey)
			result := httptest.NewRecorder()
			New(&stubBackend{err: tc.err}).ServeHTTP(result, req)
			assertError(t, result, tc.status, tc.code)
			if strings.Contains(result.Body.String(), "private database") {
				t.Fatal("database details were disclosed")
			}
			if tc.status == 503 && result.Header().Get("Retry-After") != "1" {
				t.Fatal("missing retry hint")
			}
		})
	}
}

func TestSessionCookieIsPersistentAndHTTPOnly(t *testing.T) {
	store := &stubBackend{}
	req := authenticatedRequest(http.MethodPost, "/api/demo/session", "")
	result := httptest.NewRecorder()
	New(store).ServeHTTP(result, req)
	if result.Code != 204 || result.Body.Len() != 0 || store.sessionPassed != testSession {
		t.Fatalf("unexpected session response: %d %s", result.Code, result.Body)
	}
	cookies := result.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookie || c.Value != testSession || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge <= 0 {
		t.Fatalf("unexpected cookie attributes: %+v", c)
	}
	if c.Secure {
		t.Fatal("localhost HTTP demo cookie must not require TLS")
	}
}

func TestPublicSeatsAndEventIDValidation(t *testing.T) {
	for _, id := range []string{"0", "-1", "+1", "abc", "9223372036854775808"} {
		result := httptest.NewRecorder()
		store := &stubBackend{}
		New(store).ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/api/events/"+id+"/seats", nil))
		assertError(t, result, 400, "invalid_request")
		if store.called {
			t.Fatal("invalid event ID reached store")
		}
	}
	store := &stubBackend{}
	result := httptest.NewRecorder()
	New(store).ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/api/events/1/seats", nil))
	if result.Code != 200 || store.sessionPassed != "" || !store.called {
		t.Fatalf("public read failed: %d %s", result.Code, result.Body)
	}
	if result.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("personalized seat responses must not be cached")
	}
}

func TestConfirmRequiresEmptyBodyAndUUID(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/api/holds/not-a-uuid/confirm", ""},
		{"/api/holds/" + testHold + "/confirm", `{}`},
	} {
		store := &stubBackend{}
		result := httptest.NewRecorder()
		New(store).ServeHTTP(result, authenticatedRequest(http.MethodPost, tc.path, tc.body))
		assertError(t, result, 400, "invalid_request")
		if store.called {
			t.Fatal("invalid confirmation reached store")
		}
	}
	result := httptest.NewRecorder()
	New(&stubBackend{}).ServeHTTP(result, authenticatedRequest(http.MethodPost, "/api/holds/"+testHold+"/confirm", ""))
	if result.Code != 200 || !strings.Contains(result.Body.String(), `"ticket_id"`) {
		t.Fatalf("confirmation failed: %d %s", result.Code, result.Body)
	}
}

func TestHealthReportsDatabaseOutage(t *testing.T) {
	result := httptest.NewRecorder()
	New(&stubBackend{err: errors.New("offline")}).ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assertError(t, result, 503, "temporarily_unavailable")
}

func authenticatedRequest(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession})
	return req
}

func assertError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("got status %d, want %d: %s", response.Code, status, response.Body)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Error.Code != code || body.Error.Message == "" {
		t.Fatalf("unexpected error response: %s (%v)", response.Body, err)
	}
}
