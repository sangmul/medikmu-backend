DROP TRIGGER IF EXISTS documents_lock_issued ON documents;
DROP FUNCTION IF EXISTS documents_lock_issued();
DROP TABLE IF EXISTS documents;
DROP TABLE IF EXISTS document_counters;
