-- name: LockCapturePurgeShared :exec
-- params: prefixes
select pg_advisory_xact_lock_shared(735494, hashtext(prefix))
from unnest($1::text[]) as ancestors (prefix);
