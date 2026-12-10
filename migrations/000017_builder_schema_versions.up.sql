-- Ref: .teos/sections/14-prompt-builder.md # optimistic schema mutation
-- concurrency. Opaque integer versions do not depend on timestamp resolution.
ALTER TABLE builder_fields ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE builder_templates ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
