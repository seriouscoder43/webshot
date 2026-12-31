-- name: CheckCaptureGateway :one
-- params: gateway_id, attempt_id
select
    coalesce(
        not revoked and reserved and deadline > now() and gateway_id = $1::text,
        false
    )::boolean as alive
from capture_attempt
where attempt_id = $2;
