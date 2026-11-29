package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Kor1n3110/seat-booking/internal/booking"
	"github.com/Kor1n3110/seat-booking/web"
)

const sessionCookie = "demo_session"

// Backend is implemented by booking.Store. Keeping the boundary explicit lets
// HTTP validation be tested independently of PostgreSQL.
type Backend interface {
	EnsureSession(context.Context, string) (string, error)
	GetSeats(context.Context, int64, string) (booking.Event, error)
	CreateHold(context.Context, string, string, int64) (booking.Hold, bool, error)
	Confirm(context.Context, string, string) (booking.Ticket, error)
	Ping(context.Context) error
}

type handler struct {
	store Backend
	page  *template.Template
}

// New serves the page and API from one origin. All booking decisions are made
// by the database-backed store, not by the browser or in-memory state.
func New(store Backend) http.Handler {
	h := &handler{store: store, page: template.Must(template.ParseFS(web.Assets, "templates/event.html"))}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/demo/session", h.session)
	mux.HandleFunc("GET /api/events/{event_id}/seats", h.seats)
	mux.HandleFunc("POST /api/holds", h.create)
	mux.HandleFunc("POST /api/holds/{hold_id}/confirm", h.confirm)
	mux.HandleFunc("GET /events/{event_id}", h.event)
	mux.HandleFunc("GET /healthz", h.health)
	static, err := fs.Sub(web.Assets, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/events/1", http.StatusSeeOther)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "Не найдено")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/healthz" {
			w.Header().Set("Cache-Control", "no-store")
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/events/") {
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
		}
		mux.ServeHTTP(w, r)
	})
}

func (h *handler) session(w http.ResponseWriter, r *http.Request) {
	id, err := h.store.EnsureSession(r.Context(), readSession(r))
	if err != nil {
		respondError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: id, Path: "/", HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode,
		MaxAge: 365 * 24 * 60 * 60,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) seats(w http.ResponseWriter, r *http.Request) {
	id, ok := positiveID(r.PathValue("event_id"))
	if !ok {
		invalid(w)
		return
	}
	event, err := h.store.GetSeats(r.Context(), id, readSession(r))
	if err != nil {
		respondError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, event)
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	sessionID := readSession(r)
	if sessionID == "" {
		respondError(w, booking.ErrSessionRequired)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !booking.ValidUUID(key) || len(r.Header.Values("Idempotency-Key")) != 1 {
		invalid(w)
		return
	}
	var input struct {
		SeatID int64 `json:"seat_id"`
	}
	if err := decodeJSON(w, r, &input); err != nil || input.SeatID <= 0 {
		invalid(w)
		return
	}
	hold, created, err := h.store.CreateHold(r.Context(), sessionID, key, input.SeatID)
	if err != nil {
		respondError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, hold)
}

func (h *handler) confirm(w http.ResponseWriter, r *http.Request) {
	sessionID := readSession(r)
	if sessionID == "" {
		respondError(w, booking.ErrSessionRequired)
		return
	}
	holdID := r.PathValue("hold_id")
	if !booking.ValidUUID(holdID) {
		invalid(w)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || len(strings.TrimSpace(string(body))) != 0 {
		invalid(w)
		return
	}
	ticket, err := h.store.Confirm(r.Context(), sessionID, holdID)
	if err != nil {
		respondError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ticket)
}

func (h *handler) event(w http.ResponseWriter, r *http.Request) {
	id, ok := positiveID(r.PathValue("event_id"))
	if !ok {
		invalid(w)
		return
	}
	if _, err := h.store.GetSeats(r.Context(), id, ""); err != nil {
		respondError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// The parsed, embedded template has no user-defined executable content.
	_ = h.page.Execute(w, struct{ EventID int64 }{EventID: id})
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := h.store.Ping(ctx); err != nil {
		respondError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func readSession(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || !booking.ValidUUID(cookie.Value) {
		return ""
	}
	return cookie.Value
}

func positiveID(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil && id > 0
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected exactly one JSON value")
	}
	return nil
}

func invalid(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
}

func respondError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, booking.ErrSessionRequired):
		writeError(w, http.StatusUnauthorized, "session_required", "Необходима демосессия")
	case errors.Is(err, booking.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Не найдено")
	case errors.Is(err, booking.ErrSeatUnavailable):
		writeError(w, http.StatusConflict, "seat_unavailable", "Место уже занято")
	case errors.Is(err, booking.ErrHoldExpired):
		writeError(w, http.StatusConflict, "hold_expired", "Время бронирования истекло")
	case errors.Is(err, booking.ErrKeyReused):
		writeError(w, http.StatusConflict, "idempotency_key_reused", "Ключ операции уже использован для другого места")
	default:
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Сервис временно недоступен. Повторите запрос")
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{Error: struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
