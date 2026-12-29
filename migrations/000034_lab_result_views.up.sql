-- Which lab results an account has opened in the patient app (#30): the first read clears "new".
-- lab_result_id is the id of a lab order item; it has no foreign key here because the labs module owns that table and
-- a result is never deleted, only cancelled.
CREATE TABLE lab_result_views (
    lab_result_id uuid        NOT NULL,
    user_id       uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    viewed_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (lab_result_id, user_id)
);
