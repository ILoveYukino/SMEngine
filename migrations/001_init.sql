CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE IF NOT EXISTS workspaces (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS stories (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  name text NOT NULL, description text NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS branches (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), story_id uuid NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
  name text NOT NULL, description text NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS threads (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), branch_id uuid NOT NULL REFERENCES branches(id) ON DELETE CASCADE,
  name text NOT NULL, description text NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS sessions (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), thread_id uuid NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
  name text NOT NULL DEFAULT '', started_at timestamptz NOT NULL DEFAULT now(), ended_at timestamptz
);

CREATE TABLE IF NOT EXISTS memory_items (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  scope_type text NOT NULL CHECK (scope_type IN ('WORKSPACE','STORY','BRANCH','THREAD')),
  workspace_id uuid REFERENCES workspaces(id) ON DELETE CASCADE,
  story_id uuid REFERENCES stories(id) ON DELETE CASCADE,
  branch_id uuid REFERENCES branches(id) ON DELETE CASCADE,
  thread_id uuid REFERENCES threads(id) ON DELETE CASCADE,
  kind text NOT NULL CHECK (kind IN ('world','character','state','relationship','event','plot','rule','note','checkpoint')),
  title text NOT NULL DEFAULT '', content text NOT NULL,
  data jsonb NOT NULL DEFAULT '{}'::jsonb, status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','candidate','archived','superseded')),
  confidence text NOT NULL DEFAULT 'confirmed' CHECK (confidence IN ('confirmed','observed','inferred','proposed')),
  source_session_id uuid REFERENCES sessions(id) ON DELETE SET NULL,
  source_text text NOT NULL DEFAULT '', valid_at timestamptz, recorded_at timestamptz NOT NULL DEFAULT now(),
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (
    (scope_type='WORKSPACE' AND workspace_id IS NOT NULL AND story_id IS NULL AND branch_id IS NULL AND thread_id IS NULL) OR
    (scope_type='STORY' AND story_id IS NOT NULL AND workspace_id IS NULL AND branch_id IS NULL AND thread_id IS NULL) OR
    (scope_type='BRANCH' AND branch_id IS NOT NULL AND workspace_id IS NULL AND story_id IS NULL AND thread_id IS NULL) OR
    (scope_type='THREAD' AND thread_id IS NOT NULL AND workspace_id IS NULL AND story_id IS NULL AND branch_id IS NULL)
  )
);
CREATE INDEX IF NOT EXISTS memory_items_scope_idx ON memory_items(scope_type, workspace_id, story_id, branch_id, thread_id, kind, status);
CREATE INDEX IF NOT EXISTS memory_items_search_idx ON memory_items USING gin (to_tsvector('simple', coalesce(title,'') || ' ' || content));

CREATE TABLE IF NOT EXISTS memory_versions (
  id bigserial PRIMARY KEY, memory_id uuid NOT NULL REFERENCES memory_items(id) ON DELETE CASCADE,
  scope_type text NOT NULL, content text NOT NULL, data jsonb NOT NULL, status text NOT NULL,
  changed_at timestamptz NOT NULL DEFAULT now(), change_note text NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS promotions (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), source_memory_id uuid NOT NULL REFERENCES memory_items(id) ON DELETE CASCADE,
  target_scope_type text NOT NULL CHECK (target_scope_type IN ('BRANCH','STORY','WORKSPACE')),
  target_id uuid NOT NULL, promoted_memory_id uuid REFERENCES memory_items(id) ON DELETE SET NULL,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected')),
  reason text NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT now(), reviewed_at timestamptz
);
CREATE TABLE IF NOT EXISTS extraction_jobs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  raw_text text NOT NULL, status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','processed','failed')),
  candidate_count integer NOT NULL DEFAULT 0, error text NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT now(), processed_at timestamptz
);

CREATE OR REPLACE FUNCTION sme_touch_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN NEW.updated_at = now(); RETURN NEW; END $$;
DROP TRIGGER IF EXISTS memory_items_touch ON memory_items;
CREATE TRIGGER memory_items_touch BEFORE UPDATE ON memory_items FOR EACH ROW EXECUTE FUNCTION sme_touch_updated_at();
