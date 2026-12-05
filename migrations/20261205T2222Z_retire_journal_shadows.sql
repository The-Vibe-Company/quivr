-- Start the full claim retention window when the worker first visits a key.
-- Both current and previous writers may omit the nullable column.
ALTER TABLE journal_request_claims ADD COLUMN retention_started_at timestamptz;
