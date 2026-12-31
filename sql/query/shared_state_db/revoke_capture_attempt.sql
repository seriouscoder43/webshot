-- name: RevokeCaptureAttempt :exec
update capture_attempt set revoked = true
where job_id = $1;
