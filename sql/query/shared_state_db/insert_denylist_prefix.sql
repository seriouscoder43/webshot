-- name: InsertDenylistPrefix :exec
-- params: prefix
-- Serialize equal hash keys before the exclusion check. Otherwise concurrent
-- speculative inserts can try to read a discarded TOAST value.
insert into host_denylist (prefix_key, reason)
select
    $1::text,
    'deny_and_purge'
from pg_advisory_xact_lock(735495, hashtext($1))
on conflict on constraint host_denylist_prefix_excl do nothing;
