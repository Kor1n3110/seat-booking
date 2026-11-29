\set ON_ERROR_STOP on
\pset pager off
-- Run only against the dedicated TEST_DATABASE_URL. The schema and all fixtures
-- are rolled back at the end; an existing schema causes an error, never a drop.
BEGIN;
CREATE SCHEMA seat_booking_perf;
SET LOCAL search_path = seat_booking_perf, pg_catalog;
SET LOCAL timezone = 'UTC';
\ir ../migrations/001_booking.sql

INSERT INTO events (id, title)
SELECT e, 'Performance meetup ' || e FROM generate_series(1, 100) AS e;

INSERT INTO event_seats (id, event_id, row_label, seat_no)
SELECT (e - 1) * 100 + n, e, chr(65 + (n - 1) / 10), (n - 1) % 10 + 1
FROM generate_series(1, 100) AS e CROSS JOIN generate_series(1, 100) AS n;

INSERT INTO demo_sessions (id)
SELECT md5('session-' || n)::uuid FROM generate_series(1, 10000) AS n;

-- Ten historical, explicitly expired reservations per seat.
INSERT INTO holds (id, seat_id, session_id, create_key, status, created_at, expires_at)
SELECT md5('history-' || n)::uuid,
       (n - 1) % 10000 + 1,
       md5('session-' || ((n - 1) % 10000 + 1))::uuid,
       md5('history-key-' || n)::uuid,
       'expired',
       timestamptz '2026-01-01 00:00:00+00' + (n / 10000) * interval '10 minutes',
       timestamptz '2026-01-01 00:05:00+00' + (n / 10000) * interval '10 minutes'
FROM generate_series(1, 100000) AS n;

-- Per event: 50 tickets, 20 live holds, 10 logically expired holds whose stored
-- status is still held, and 20 seats with no current reservation.
INSERT INTO holds (id, seat_id, session_id, create_key, status,
                   created_at, expires_at, confirmed_at, ticket_id)
SELECT md5('current-' || s.id)::uuid, s.id,
       md5('session-' || s.id)::uuid, md5('current-key-' || s.id)::uuid,
       CASE WHEN (s.id - 1) % 100 < 50 THEN 'confirmed' ELSE 'held' END,
       transaction_timestamp() - interval '2 days',
       CASE WHEN (s.id - 1) % 100 >= 70
            THEN transaction_timestamp() - interval '1 day'
            ELSE transaction_timestamp() + interval '1 day' END,
       CASE WHEN (s.id - 1) % 100 < 50
            THEN transaction_timestamp() - interval '1 day' END,
       CASE WHEN (s.id - 1) % 100 < 50 THEN md5('ticket-' || s.id)::uuid END
FROM event_seats AS s WHERE (s.id - 1) % 100 < 80;

ANALYZE events;
ANALYZE event_seats;
ANALYZE demo_sessions;
ANALYZE holds;

SELECT version();
SELECT 'events' AS relation, count(*) AS rows FROM events
UNION ALL SELECT 'event_seats', count(*) FROM event_seats
UNION ALL SELECT 'demo_sessions', count(*) FROM demo_sessions
UNION ALL SELECT 'holds', count(*) FROM holds;
SELECT status, count(*) AS rows FROM holds GROUP BY status ORDER BY status;
SELECT c.relname, pg_size_pretty(pg_relation_size(c.oid)) AS heap,
       pg_size_pretty(pg_indexes_size(c.oid)) AS indexes,
       pg_size_pretty(pg_total_relation_size(c.oid)) AS total
FROM pg_class AS c JOIN pg_namespace AS n ON n.oid = c.relnamespace
WHERE n.nspname = 'seat_booking_perf' AND c.relkind = 'r'
ORDER BY c.relname;

-- Exact copy of booking.SeatsQuery; arguments: event 42 and viewer owning seat 4151.
PREPARE seat_plan(bigint, uuid) AS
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
ORDER BY s.row_label, s.seat_no;

EXPLAIN (ANALYZE, BUFFERS)
EXECUTE seat_plan(42, md5('session-4151')::uuid);

-- Validate the output mix independently from the EXPLAIN instrumentation.
SELECT count(*) FILTER (WHERE h.status = 'confirmed') AS confirmed,
       count(*) FILTER (WHERE h.status = 'held' AND h.expires_at > transaction_timestamp()) AS held,
       count(*) FILTER (WHERE h.id IS NULL OR (h.status = 'held' AND h.expires_at <= transaction_timestamp())) AS available
FROM event_seats s
LEFT JOIN holds h ON h.seat_id=s.id AND h.status IN ('held', 'confirmed')
WHERE s.event_id=42;

DEALLOCATE seat_plan;
ROLLBACK;
