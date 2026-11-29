-- §03: spawn records the real argv — the session row must be honest
-- about what the PTY runs, not just the shell/executable field.
ALTER TABLE sessions ADD COLUMN argv TEXT NOT NULL DEFAULT '[]';
