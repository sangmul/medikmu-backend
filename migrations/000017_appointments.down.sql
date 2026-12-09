DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS appointment_events;
DROP TABLE IF EXISTS appointments;
DROP FUNCTION IF EXISTS appointment_end(timestamptz, integer);
