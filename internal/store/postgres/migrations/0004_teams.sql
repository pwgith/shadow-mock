-- The team a global mapping's set belongs to, written by the management app beside the mapping. Shared mock
-- traffic the mapping serves counts for that team (SP-D.5). Null for a mapping with no team, and for one the
-- admin API stored.
ALTER TABLE engine.mappings ADD COLUMN team_id text;
