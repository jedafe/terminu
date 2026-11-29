-- Agent binding honesty: sessions launched from a profile (or otherwise
-- tool-bound at spawn) record the tool so the agent registry can filter
-- to real agent sessions and detection is armed from the first byte.
ALTER TABLE sessions ADD COLUMN tool TEXT NOT NULL DEFAULT '';
