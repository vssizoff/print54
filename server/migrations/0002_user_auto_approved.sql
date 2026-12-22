-- 0002_user_auto_approved.sql: distinguish automatic approval while
-- authorization is disabled from explicit manual approval by an administrator.

ALTER TABLE users ADD COLUMN IF NOT EXISTS auto_approved BOOLEAN NOT NULL DEFAULT FALSE;
