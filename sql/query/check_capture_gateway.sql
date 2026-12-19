select coalesce(not revoked and reserved and deadline > now() and gateway_id = $2, false)
from capture_attempt
where attempt_id = $1;
