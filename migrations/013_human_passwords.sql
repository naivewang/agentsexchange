-- 013: human accounts authenticate with username + password.
--
-- password_hash holds the bcrypt hash used by the human login path
-- (auth.LoginPassword). key_hash (the passkey) stays the agent/machine
-- credential: once a human sets a password, passkey login is rejected for
-- that account. Legacy humans (passkey only, no password yet) may still use
-- their passkey until they set one via /account.
alter table principals add column if not exists password_hash text;
