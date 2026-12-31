-- name: ReleaseCaptureAttempt :exec
update capture_attempt set
    reserved = false, revoked = true, result = null, result_submitted_at = null
where job_id = $1;
