-- SQLite cannot drop columns with CHECK constraints portably in older
-- versions; the down migration recreates the table without the column.
-- In practice rotation state is operational, and downgrade is a dev-only
-- path.
ALTER TABLE nodes DROP COLUMN pending_key_state;
