-- name: ClaimArchiveDeletion :one
-- params: timeout_seconds
update archive_deletion
set ready_at = clock_timestamp() + $1::double precision * interval '1 second'
where
    id = (
        select id from archive_deletion
        where ready_at <= now()
        order by ready_at, id
        limit 1 for update skip locked
    )
returning id, traceparent;
