-- name: CaptureQueueLock :exec
select pg_advisory_xact_lock(735491);
