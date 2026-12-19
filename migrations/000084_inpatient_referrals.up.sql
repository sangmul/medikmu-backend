-- Referrals out of and into the clinic (#69).

CREATE TABLE referrals (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id          uuid NOT NULL REFERENCES facilities (id),
    direction            text NOT NULL CHECK (direction IN ('in', 'out')),
    admission_id         uuid REFERENCES admissions (id),
    patient_name         text NOT NULL,
    age                  text NOT NULL DEFAULT '',
    sex                  text NOT NULL DEFAULT '' CHECK (sex IN ('', 'M', 'F')),
    reason               text NOT NULL,
    urgent               boolean NOT NULL DEFAULT false,
    facility_name        text NOT NULL,
    status               text NOT NULL CHECK (status IN ('letter_sent', 'accepted_by_hospital', 'ambulance_on_the_way', 'arrived', 'cancelled', 'waiting_for_you', 'accepted', 'declined')),
    letter               jsonb,
    ambulance            jsonb,
    accepted_by          text NOT NULL DEFAULT '',
    checks               jsonb NOT NULL DEFAULT '{"bed": false, "doctor": false}',
    declined_reason      text NOT NULL DEFAULT '',
    summary_text         text,
    summary_read         boolean NOT NULL DEFAULT false,
    admission_created_id uuid REFERENCES admissions (id),
    created_by           uuid NOT NULL REFERENCES users (id),
    created_at           timestamptz NOT NULL DEFAULT now(),
    CHECK ((direction = 'out') = (status IN ('letter_sent', 'accepted_by_hospital', 'ambulance_on_the_way', 'arrived', 'cancelled')))
);

CREATE INDEX referrals_facility_idx ON referrals (facility_id, created_at DESC, id DESC);
-- One open outgoing referral per stay (the race-free referral_open).
CREATE UNIQUE INDEX referrals_open_out ON referrals (facility_id, admission_id)
    WHERE direction = 'out' AND admission_id IS NOT NULL AND status IN ('letter_sent', 'accepted_by_hospital', 'ambulance_on_the_way');

CREATE TABLE referral_events (
    id          bigserial PRIMARY KEY,
    referral_id uuid NOT NULL REFERENCES referrals (id) ON DELETE CASCADE,
    facility_id uuid NOT NULL REFERENCES facilities (id),
    at          timestamptz NOT NULL,
    text        text NOT NULL
);

CREATE INDEX referral_events_idx ON referral_events (referral_id, id);
