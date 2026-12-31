-- name: BindCaptureGateway :one
-- params: gateway_id, token
update capture_attempt set gateway_id = $1::text
where
    token = $2 and (gateway_id is null or gateway_id = $1::text)
    and not revoked and reserved and deadline > now()
returning attempt_id, deadline::timestamptz as deadline;
