-- Serialize equal hash keys before the exclusion check. Otherwise concurrent
-- speculative inserts can try to read a discarded TOAST value.
insert into host_allowlist (prefix_key, reason)
select
    $1,
    $2
from pg_advisory_xact_lock(735496, hashtext($1))
on conflict on constraint host_allowlist_prefix_excl do nothing
