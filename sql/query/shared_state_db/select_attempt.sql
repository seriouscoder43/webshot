-- name: SelectAttempt :one
-- params: with_result, job_id
select
    a.attempt_id,
    j.status,
    j.deadline as job_deadline,
    j.link,
    a.token,
    a.deadline,
    coalesce(a.pod_uid, '') as pod_uid,
    a.revoked,
    a.reserved,
    (case when $1::boolean then a.result end)::bytea as result,
    a.downloaded,
    a.terminated,
    a.creation_requested,
    a.replacing
from capture_attempt a join crawl_job j on j.id = a.job_id
where a.job_id = $2;
