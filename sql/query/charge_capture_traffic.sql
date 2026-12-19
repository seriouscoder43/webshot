update capture_attempt set downloaded = downloaded + $3
where
    attempt_id = $1 and gateway_id = $2 and not revoked and reserved and deadline > now()
    and downloaded + $3 <= $4;
