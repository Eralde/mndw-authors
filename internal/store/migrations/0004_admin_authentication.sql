-- Admin access is per session; the account keeps the encrypted authenticator secret and the last accepted step.
ALTER TABLE accounts ADD COLUMN is_blocked INTEGER NOT NULL DEFAULT 0 CHECK (is_blocked IN (0, 1));
ALTER TABLE accounts ADD COLUMN totp_secret BLOB CHECK (totp_secret IS NULL OR length(totp_secret) >= 28);
ALTER TABLE accounts ADD COLUMN totp_pending_secret BLOB CHECK (totp_pending_secret IS NULL OR length(totp_pending_secret) >= 28);
ALTER TABLE accounts ADD COLUMN totp_last_step INTEGER;
ALTER TABLE accounts ADD COLUMN admin_enrollment_hash BLOB CHECK (admin_enrollment_hash IS NULL OR length(admin_enrollment_hash) = 32);
ALTER TABLE accounts ADD COLUMN admin_enrollment_expires_at INTEGER CHECK (
    (admin_enrollment_hash IS NULL) = (admin_enrollment_expires_at IS NULL)
);

ALTER TABLE sessions ADD COLUMN admin_totp_verified INTEGER NOT NULL DEFAULT 0 CHECK (admin_totp_verified IN (0, 1));
ALTER TABLE sessions ADD COLUMN admin_enrollment_authorized INTEGER NOT NULL DEFAULT 0 CHECK (admin_enrollment_authorized IN (0, 1));
