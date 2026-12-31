-- name: ChargeCaptureTraffic :execrows
-- params: bytes, attempt_id, gateway_id, traffic_limit
update capture_attempt set downloaded = downloaded + $1::bigint
where
    attempt_id = $2 and gateway_id = $3::text
    and not revoked and reserved and deadline > now()
    and downloaded + $1::bigint <= $4::bigint;
