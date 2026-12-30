CREATE INDEX IF NOT EXISTS lab_run_user_lab_idx ON lab_run (user_id, lab_id, created_at DESC);
