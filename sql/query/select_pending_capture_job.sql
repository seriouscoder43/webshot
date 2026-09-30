select id from crawl_job
where status = 'pending'
order by created_at, id
limit 1 for update skip locked;
