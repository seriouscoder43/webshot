-- name: InsertPurgeRequest :exec
-- params: id, prefix, traceparent
-- A newer request must survive acknowledgement of an older scan.
insert into purge_request (id, denylist_id, traceparent)
values ($1, (
    select id from host_denylist
    where prefix_key = $2
), $3)
on conflict (denylist_id) do update
    set id = excluded.id, traceparent = excluded.traceparent, ready_at = excluded.ready_at;
