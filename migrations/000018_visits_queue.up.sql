-- Visits and queue (Phase 2 #14). Additive. A visit is the appointments row; the queue columns (checked_in_at, called_at,
-- call_count, in_room_at, completed_at) exist since 000017. This adds the facility call settings and the call sequence.

-- One row per facility, created on first save or first call. call_seq is the facility-wide counter behind
-- "now calling": it grows by one in the same transaction as every call, so a waiting-room screen can tell a new
-- call from one it already announced. (A sequence per facility would be overkill; see docs/design/appointments.md.)
CREATE TABLE facility_call_settings (
    facility_id     uuid        PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    speech_template text        NOT NULL DEFAULT 'Pasien atas nama {nama}, silakan masuk ke {ruang}, {dokter}.'
                                CHECK (char_length(speech_template) BETWEEN 1 AND 300),
    screen_template text        NOT NULL DEFAULT 'Silakan masuk ke {ruang}, {dokter}'
                                CHECK (char_length(screen_template) BETWEEN 1 AND 300),
    room            text        NOT NULL DEFAULT 'ruang praktik' CHECK (char_length(room) BETWEEN 1 AND 50),
    repeat          smallint    NOT NULL DEFAULT 2 CHECK (repeat BETWEEN 1 AND 5),
    call_seq        bigint      NOT NULL DEFAULT 0,
    updated_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- The call_seq the visit got at its latest call (0 = never called).
ALTER TABLE appointments ADD COLUMN call_seq bigint NOT NULL DEFAULT 0;
