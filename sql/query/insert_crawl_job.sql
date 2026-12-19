insert into crawl_job (id, link, status, traceparent, deadline)
values ($1, $2, 'pending', $3, now() + $4 * interval '1 second')
returning created_at, deadline;
