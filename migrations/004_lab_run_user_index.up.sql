CREATE INDEX IF NOT EXISTS lab_run_user_created_idx ON lab_run (user_id, created_at DESC);
