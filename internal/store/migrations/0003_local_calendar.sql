-- The local calendar, and the columns a draft needs to be settled.

CREATE TABLE events (
    id        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    title     text NOT NULL,
    start_at  timestamptz NOT NULL,
    end_at    timestamptz NOT NULL CHECK (end_at > start_at),
    zone      text NOT NULL,
    attendees text[] NOT NULL DEFAULT '{}',
    version   bigint NOT NULL DEFAULT 1
);
CREATE INDEX events_time ON events (start_at, end_at);

-- The first result of every write. No foreign key: a cancel deletes the event.
-- result is the event as written for create and move, and '{}' for cancel.
CREATE TABLE calendar_keys (
    key      text PRIMARY KEY,
    op       text NOT NULL CHECK (op IN ('create', 'move', 'cancel')),
    event_id uuid NOT NULL,
    result   json NOT NULL
);

-- call_id is the propose_change tool call the draft answers. settled_at is
-- when the outcome was saved; decided_at stays the time of the decision.
ALTER TABLE approvals
    ADD COLUMN call_id    text NOT NULL DEFAULT '',
    ADD COLUMN settled_at timestamptz,
    ADD COLUMN code       text NOT NULL DEFAULT '',
    ADD COLUMN reason     text NOT NULL DEFAULT '';
