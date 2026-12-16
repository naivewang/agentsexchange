-- 014: Steam-Guard style recovery codes for human password reset.
--
-- Single-use, permanent (no expiry), stored hashed (sha256 of the normalized
-- code); the plaintext is shown once at generation. Regenerating a set
-- deletes the old rows. Consumed on redemption by the reset flow.
create table if not exists recovery_codes (
  id           bigserial primary key,
  principal_id bigint not null references principals(id) on delete cascade,
  code_hash    text not null,
  used_at      timestamptz,
  created_at   timestamptz not null default now()
);
create index if not exists recovery_codes_principal_idx on recovery_codes(principal_id);
