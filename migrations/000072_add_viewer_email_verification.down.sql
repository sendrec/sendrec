DROP TABLE IF EXISTS viewer_email_codes;
ALTER TABLE users DROP COLUMN IF EXISTS verify_viewer_emails;
ALTER TABLE organizations DROP COLUMN IF EXISTS verify_viewer_emails;
