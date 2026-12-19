DROP TABLE IF EXISTS waste_entries;
DROP TABLE IF EXISTS hand_hygiene_audits;
DROP TABLE IF EXISTS incidents;
DROP TABLE IF EXISTS incident_counters;
DROP FUNCTION IF EXISTS waste_entries_guard();
DROP FUNCTION IF EXISTS append_only_guard();
DROP FUNCTION IF EXISTS incidents_guard();
