-- A link for a new account can name it, so that several people can have one at the same time.
-- NULL: whoever opens it chooses the login. That is only for the first account.
ALTER TABLE setup_tokens ADD COLUMN login TEXT COLLATE NOCASE;

-- The login of an account that was deleted after it had asked for the job, or ''.
ALTER TABLE jobs ADD COLUMN deleted_actor TEXT NOT NULL DEFAULT '';

-- How often in a row the agent has ended soon after it was asked for the job.
ALTER TABLE jobs ADD COLUMN losses INTEGER NOT NULL DEFAULT 0;
