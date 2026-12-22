CREATE TABLE IF NOT EXISTS user_consents (
    id               BIGSERIAL PRIMARY KEY,
    user_id          UUID REFERENCES users(id) ON DELETE SET NULL,
    subject_user_id  UUID NOT NULL,
    email_snapshot   TEXT NOT NULL,
    consent_type     TEXT NOT NULL,
    document_version TEXT NOT NULL,
    ip_address       TEXT NOT NULL DEFAULT '',
    user_agent       TEXT NOT NULL DEFAULT '',
    source           TEXT NOT NULL DEFAULT 'web_signup',
    accepted_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS user_consents_user_type_idx
    ON user_consents (user_id, consent_type, accepted_at DESC);

CREATE INDEX IF NOT EXISTS user_consents_subject_idx
    ON user_consents (subject_user_id, accepted_at DESC);
