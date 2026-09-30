select not revoked and reserved and deadline > now() and gateway_id = $2
from capture_attempt
where job_id = $1;
