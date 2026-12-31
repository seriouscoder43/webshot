-- name: ConfirmCaptureTermination :execrows
update capture_attempt set terminated = true
where attempt_id = $1;
