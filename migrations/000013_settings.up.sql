-- Practitioner profile, waiting-room call settings and connected apps. Additive.

-- Licence verification and the STRA expiry live next to the credentials from migration 000008.
ALTER TABLE practitioner_credentials
    ADD COLUMN stra_expiry         date,
    ADD COLUMN licence_verified_at timestamptz,
    ADD COLUMN licence_verified_by uuid REFERENCES users (id) ON DELETE SET NULL;

-- Person-level professional profile (the same in every facility).
CREATE TABLE practitioner_profiles (
    user_id       uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    specialty     text        NOT NULL DEFAULT '',
    title         text        NOT NULL DEFAULT '',
    bio           text        NOT NULL DEFAULT '',
    photo_file_id uuid REFERENCES files (id) ON DELETE SET NULL,
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE call_settings (
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    speech      text        NOT NULL,
    screen      text        NOT NULL DEFAULT '',
    room        text        NOT NULL DEFAULT '',
    repeat      smallint    NOT NULL CHECK (repeat BETWEEN 1 AND 5),
    rate        numeric(3, 2) NOT NULL CHECK (rate BETWEEN 0.5 AND 1.5),
    voice       text        NOT NULL DEFAULT '',
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, facility_id)
);

-- A facility-scope connection has user_id NULL; a user-scope one (a personal calendar) carries the user.
CREATE TABLE integration_connections (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id      uuid        REFERENCES users (id) ON DELETE CASCADE,
    key          text        NOT NULL,
    connected    boolean     NOT NULL,
    connected_at timestamptz,
    connected_by uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX integration_connections_scope_idx
    ON integration_connections (facility_id, key, COALESCE(user_id, '00000000-0000-0000-0000-000000000000'::uuid));
