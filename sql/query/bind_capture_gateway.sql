update capture_attempt set gateway_id = $2
where
    token = $1 and (gateway_id is null or gateway_id = $2) and not revoked
    and reserved and deadline > now()
returning attempt_id, deadline;
