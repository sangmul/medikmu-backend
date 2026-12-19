DROP TABLE IF EXISTS posted_stock_moves;
DROP TRIGGER IF EXISTS day_closes_locked ON day_closes;
DROP TRIGGER IF EXISTS journal_manual_entries_locked ON journal_manual_entries;
DROP FUNCTION IF EXISTS accounting_refuse_locked();
DROP TABLE IF EXISTS month_closes;
DROP FUNCTION IF EXISTS month_closes_keep_lock();
ALTER TABLE journal_manual_entries DROP COLUMN IF EXISTS source;
