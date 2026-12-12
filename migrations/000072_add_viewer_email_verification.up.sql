-- A workspace can require email-gate viewers to prove their address with a
-- one-time code. Org videos follow the org's setting, personal videos the
-- owner's, the same precedence as retention_days.
ALTER TABLE organizations ADD COLUMN verify_viewer_emails BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE users ADD COLUMN verify_viewer_emails BOOLEAN NOT NULL DEFAULT false;

-- One row per share link and address. The row outlives its code so the
-- hourly send budget survives resends and confirmations.
CREATE TABLE viewer_email_codes (
    share_token TEXT NOT NULL,
    email TEXT NOT NULL,
    code_hash TEXT NOT NULL,
    attempts INT NOT NULL DEFAULT 0,
    sends INT NOT NULL DEFAULT 1,
    window_started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (share_token, email)
);

CREATE INDEX idx_viewer_email_codes_window ON viewer_email_codes (window_started_at);
