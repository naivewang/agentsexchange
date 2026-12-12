-- 006_invites
-- Single-use invite codes for human account activation.
-- A code is minted by root; the redeemer chooses their own name and passkey.
create table if not exists invites (
  code        text primary key,
  created_by  bigint references principals(id),
  used_by     bigint references principals(id),
  created_at  timestamptz not null default now(),
  used_at     timestamptz
);
