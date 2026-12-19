update capture_attempt set result = $2, revoked = true
where attempt_id = $1 and result is null and not revoked and deadline > clock_timestamp();
