-- Digital Buku KIA parts the mother fills in herself (#35): birth plan checklist, baby movement counter, child development
-- milestones. Patient-generated, owned by the family member: no facility_id (not clinic data). Clinic staff see them only
-- through a sharing grant (scope kia).
CREATE TABLE birth_plan_items (
    family_member_id uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    item_id          text        NOT NULL CHECK (item_id IN ('due', 'family', 'money', 'jkn', 'place', 'ktp', 'donor', 'vehicle', 'sticker', 'kb')),
    done             boolean     NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (family_member_id, item_id)
);

-- One row per member per day (the day in the member's time zone). count never passes 10 and never goes down.
CREATE TABLE movement_counts (
    family_member_id uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    day              date        NOT NULL,
    count            int         NOT NULL CHECK (count BETWEEN 0 AND 10),
    first_at         timestamptz NOT NULL,
    last_at          timestamptz NOT NULL,
    completed_at     timestamptz,
    PRIMARY KEY (family_member_id, day)
);

-- Answers are kept by question id, so they survive a new version of the question bank.
CREATE TABLE milestone_answers (
    family_member_id uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    question_id      text        NOT NULL CHECK (char_length(question_id) BETWEEN 3 AND 20),
    age_band         text        NOT NULL,
    answer           boolean     NOT NULL,
    answered_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (family_member_id, question_id)
);
