package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kor1n3110/seat-booking/internal/booking"
	"github.com/Kor1n3110/seat-booking/internal/httpapi"
	"github.com/Kor1n3110/seat-booking/migrations"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	ttl, err := time.ParseDuration(envOr("HOLD_TTL", "5m"))
	if err != nil || ttl < time.Microsecond {
		return errors.New("HOLD_TTL must be a duration of at least 1us, for example 5m or 15s")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		// Avoid returning connection strings or passwords in startup logs.
		return errors.New("invalid DATABASE_URL")
	}
	poolConfig.MaxConns = 20
	poolConfig.ConnConfig.ConnectTimeout = 5 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return errors.New("cannot configure PostgreSQL connection pool")
	}
	defer pool.Close()
	startupCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := waitForDatabase(startupCtx, pool); err != nil {
		return err
	}
	if err := migrations.Apply(startupCtx, pool); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	server := &http.Server{
		Addr: envOr("ADDR", ":8080"), Handler: httpapi.New(booking.NewStore(pool, ttl)),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("seat-booking listening on %s (hold TTL %s)", server.Addr, ttl)
		errCh <- server.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}

func waitForDatabase(ctx context.Context, pool *pgxpool.Pool) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := pool.Ping(ctx); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("PostgreSQL did not become ready within the startup deadline")
		case <-ticker.C:
		}
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
