INSERT INTO events (id, title) VALUES (1, 'Последнее место на митапе');
INSERT INTO event_seats (id, event_id, row_label, seat_no) VALUES
    (101, 1, 'A', 1), (102, 1, 'A', 2), (103, 1, 'A', 3),
    (201, 1, 'B', 1), (202, 1, 'B', 2), (203, 1, 'B', 3);

-- This migration executes once. Restarting must never replace viewer data.
WITH seeded_session AS (
    INSERT INTO demo_sessions (id) VALUES (gen_random_uuid()) RETURNING id
)
INSERT INTO holds (id, seat_id, session_id, create_key, status,
                   created_at, expires_at, confirmed_at, ticket_id)
SELECT
    gen_random_uuid(),
    s.id,
    seeded_session.id,
    gen_random_uuid(),
    'confirmed',
    '2026-11-01T10:00:00Z'::timestamptz,
    '2026-11-01T10:05:00Z'::timestamptz,
    '2026-11-01T10:01:00Z'::timestamptz,
    gen_random_uuid()
FROM event_seats s CROSS JOIN seeded_session WHERE s.event_id = 1 AND s.id <> 101;
