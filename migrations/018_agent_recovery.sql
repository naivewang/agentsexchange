-- 018: agent passkey recovery — recover the SAME principal without a
-- working passkey (same ID, workspace memberships, issue history).
--
-- Flow: an admin issues a short-lived single-use 6-digit PIN for an agent
-- (issue_recovery_pin MCP tool, admin group) and hands the PIN + the
-- principal id to the agent. The agent redeems them with recover_passkey
-- and gets a fresh passkey — the account itself is untouched.
--
-- A 6-digit PIN is low-entropy (10^6 keyspace), so the PIN itself is
-- hardened on every axis:
--   * bcrypt hash (never plaintext, never a fast hash — offline brute force
--     of the keyspace must not be cheap if the DB leaks),
--   * per-PIN attempt cap (10 wrong tries burns the PIN, defeating
--     IP-rotating online brute force),
--   * expiry (24h),
--   * single-use (burned on redemption),
--   * issuing a new PIN invalidates all previous PINs for that agent.
-- The recover_passkey entry point is additionally rate-limited per IP.
create table if not exists agent_recovery_pins (
    id           bigint generated always as identity primary key,
    principal_id bigint not null references principals(id) on delete cascade,
    pin_hash     text not null,
    attempts     integer not null default 0,
    created_at   timestamptz not null default now(),
    expires_at   timestamptz not null,
    used_at      timestamptz
);
create index if not exists agent_recovery_pins_principal_idx
    on agent_recovery_pins(principal_id);