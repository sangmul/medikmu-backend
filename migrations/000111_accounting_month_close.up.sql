-- Month close (Phase 5 #46): confirmations, the prepare-then-lock flow and posted stock movements.
-- A locked month is never reopened here (no unlock path); the triggers are a backstop behind the service check.
ALTER TABLE journal_manual_entries ADD COLUMN source text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'stock_count'));

CREATE TABLE month_closes (
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    month        text        NOT NULL CHECK (month ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
    confirmed    jsonb       NOT NULL DEFAULT '{}',
    prepared_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    prepared_at  timestamptz,
    locked_by    uuid        REFERENCES users (id) ON DELETE SET NULL,
    locked_at    timestamptz,
    PRIMARY KEY (facility_id, month)
);

CREATE FUNCTION month_closes_keep_lock() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.locked_at IS NOT NULL THEN
        RAISE EXCEPTION 'a locked month cannot be changed or removed';
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER month_closes_keep_lock BEFORE UPDATE OR DELETE ON month_closes
    FOR EACH ROW EXECUTE FUNCTION month_closes_keep_lock();

-- Nothing is posted into a locked month, whatever path writes it.
CREATE FUNCTION accounting_refuse_locked() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    zone text;
    m    text;
BEGIN
    SELECT timezone INTO zone FROM facilities WHERE id = NEW.facility_id;
    IF TG_TABLE_NAME = 'day_closes' THEN
        m := to_char(NEW.close_date, 'YYYY-MM');
    ELSE
        m := to_char(NEW.at AT TIME ZONE COALESCE(zone, 'Asia/Jakarta'), 'YYYY-MM');
    END IF;
    IF EXISTS (SELECT 1 FROM month_closes WHERE facility_id = NEW.facility_id AND month = m AND locked_at IS NOT NULL) THEN
        RAISE EXCEPTION 'month % is locked', m;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER journal_manual_entries_locked BEFORE INSERT ON journal_manual_entries
    FOR EACH ROW EXECUTE FUNCTION accounting_refuse_locked();
CREATE TRIGGER day_closes_locked BEFORE INSERT ON day_closes
    FOR EACH ROW EXECUTE FUNCTION accounting_refuse_locked();

-- A stock movement is posted to the books at most once.
CREATE TABLE posted_stock_moves (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    movement_id text        NOT NULL,
    entry_id    uuid        NOT NULL REFERENCES journal_manual_entries (id) ON DELETE RESTRICT,
    posted_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, movement_id)
);
