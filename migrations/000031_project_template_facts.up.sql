-- Ref: .teos/sections/16-project-os.md
-- Bootstrap evidence and unresolved questions are operator-confirmed template
-- input. Persisting them keeps later repair plans honest instead of silently
-- rewriting canon to empty facts.
ALTER TABLE projects ADD COLUMN evidence_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE projects ADD COLUMN open_questions_json TEXT NOT NULL DEFAULT '[]';
