-- name: LockCapturePurge :exec
-- params: prefix
-- Wait for capture inserts holding the shared lock on this policy prefix.
select pg_advisory_xact_lock(735494, hashtext($1));
