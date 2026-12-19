-- A newer request must survive acknowledgement of an older scan.
insert into purge_request (id, prefix_key, traceparent)
values ($1, $2, $3)
on conflict (prefix_key) do update
    set id = excluded.id, traceparent = excluded.traceparent, ready_at = excluded.ready_at;
