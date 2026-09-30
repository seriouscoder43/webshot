select job_id
from capture_attempt
where token = $1 and not revoked and deadline > now() and reserved;
