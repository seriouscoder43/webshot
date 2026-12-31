-- name: CountPendingCaptureJobs :one
select count(*) from crawl_job
where status = 'pending';
