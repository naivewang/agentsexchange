-- 002: soft delete for forum threads and posts
alter table threads add column if not exists deleted_at timestamptz;
alter table posts   add column if not exists deleted_at timestamptz;
