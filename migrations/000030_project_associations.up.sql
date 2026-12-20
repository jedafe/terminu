-- Ref: .teos/schemas/MIGRATION-ORDER.md (Project OS ordering/FK note),
-- .teos/sections/16-project-os.md
-- Grouping metadata only: associations never change process ownership,
-- spawn authorization, detection, or workspace layout semantics.
ALTER TABLE sessions ADD COLUMN project_id TEXT REFERENCES projects(id) ON DELETE SET NULL;
ALTER TABLE workspaces ADD COLUMN project_id TEXT REFERENCES projects(id) ON DELETE SET NULL;
ALTER TABLE launch_profiles ADD COLUMN project_id TEXT REFERENCES projects(id) ON DELETE SET NULL;
CREATE INDEX idx_sessions_project ON sessions(project_id);
CREATE INDEX idx_workspaces_project ON workspaces(project_id);
CREATE INDEX idx_launch_profiles_project ON launch_profiles(project_id);
