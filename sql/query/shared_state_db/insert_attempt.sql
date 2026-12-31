-- name: InsertAttempt :execrows
insert into capture_attempt (job_id, attempt_id, token)
values ($1, $2, $3)
on conflict (job_id) do nothing;
