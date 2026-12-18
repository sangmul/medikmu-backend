-- Patient app bookings (Phase 2 #27). Additive.

-- What the patient chose and what it cost when they booked: the reason code and free note, and the doctor's fee at that
-- moment (integer rupiah; the fee shown later must not change if the doctor changes it).
ALTER TABLE appointments
    ADD COLUMN reason_code text CHECK (reason_code IS NULL OR char_length(reason_code) BETWEEN 1 AND 30),
    ADD COLUMN reason_note text NOT NULL DEFAULT '' CHECK (char_length(reason_note) <= 300),
    ADD COLUMN fee_amount  bigint CHECK (fee_amount IS NULL OR fee_amount >= 0);

-- "My visits": every booking of one account across facilities, and the per-account daily booking limit.
CREATE INDEX appointments_booker_idx ON appointments (booked_by_user_id, starts_at DESC) WHERE booked_by_user_id IS NOT NULL;
CREATE INDEX appointments_booker_created_idx ON appointments (booked_by_user_id, created_at DESC) WHERE booked_by_user_id IS NOT NULL;
