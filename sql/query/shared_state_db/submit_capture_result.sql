-- name: SubmitCaptureResult :execrows
update capture_attempt set
    result = $1, result_submitted_at = clock_timestamp(), revoked = true
where
    attempt_id = $2 and result is null and not revoked
    and deadline > clock_timestamp();
