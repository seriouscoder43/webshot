insert into crawl_job (id, link, status, traceparent)
values ($1, $2, 'pending', $3)
returning created_at;
