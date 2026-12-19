update purge_request
set ready_at = clock_timestamp() + $1 * interval '1 second'
where
    id = (
        select id from purge_request
        where ready_at <= now()
        order by ready_at, id
        limit 1 for update skip locked
    )
returning id, prefix_key, traceparent;
