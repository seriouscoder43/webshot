update capture_attempt set result = $2, result_submitted_at = clock_timestamp(), revoked = true
where attempt_id = $1 and result is null and not revoked and deadline > clock_timestamp();
