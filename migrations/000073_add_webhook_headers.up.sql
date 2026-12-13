-- Custom headers sent with every webhook delivery, e.g. an Authorization
-- token the receiver requires.
ALTER TABLE notification_preferences ADD COLUMN webhook_headers JSONB NOT NULL DEFAULT '{}';
