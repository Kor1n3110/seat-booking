CREATE TABLE events (
    id bigint PRIMARY KEY CHECK (id > 0),
    title text NOT NULL
);

CREATE TABLE event_seats (
    id bigint PRIMARY KEY CHECK (id > 0),
    event_id bigint NOT NULL REFERENCES events(id),
    row_label text NOT NULL CHECK (row_label <> ''),
    seat_no integer NOT NULL CHECK (seat_no > 0),
    UNIQUE (event_id, row_label, seat_no)
);

CREATE TABLE demo_sessions (
    id uuid PRIMARY KEY
);

CREATE TABLE holds (
    id uuid PRIMARY KEY,
    seat_id bigint NOT NULL REFERENCES event_seats(id),
    session_id uuid NOT NULL REFERENCES demo_sessions(id),
    create_key uuid NOT NULL,
    status text NOT NULL CHECK (status IN ('held', 'expired', 'confirmed')),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at),
    confirmed_at timestamptz,
    ticket_id uuid UNIQUE,
    UNIQUE (session_id, create_key),
    CHECK (
        (status = 'confirmed' AND confirmed_at IS NOT NULL AND ticket_id IS NOT NULL)
        OR
        (status IN ('held', 'expired') AND confirmed_at IS NULL AND ticket_id IS NULL)
    )
);

-- Physical exclusion backs up the seat-row lock protocol. Clock-dependent
-- expiry is handled in transactions, never in the index predicate.
CREATE UNIQUE INDEX holds_one_active_per_seat
    ON holds (seat_id) WHERE status IN ('held', 'confirmed');
