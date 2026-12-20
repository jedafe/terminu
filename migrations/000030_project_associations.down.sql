DROP INDEX IF EXISTS idx_launch_profiles_project;
DROP INDEX IF EXISTS idx_workspaces_project;
DROP INDEX IF EXISTS idx_sessions_project;
ALTER TABLE launch_profiles DROP COLUMN project_id;
ALTER TABLE workspaces DROP COLUMN project_id;
ALTER TABLE sessions DROP COLUMN project_id;
