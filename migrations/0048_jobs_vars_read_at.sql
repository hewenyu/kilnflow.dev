ALTER TABLE jobs ADD COLUMN vars_read_at timestamptz;
ALTER TABLE jobs ADD COLUMN vars_read_snapshot pg_snapshot;
ALTER TABLE config_versions ADD COLUMN changed_xid xid8 NOT NULL DEFAULT pg_current_xact_id();
