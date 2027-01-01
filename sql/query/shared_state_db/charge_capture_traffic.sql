-- name: ChargeCaptureTraffic :one
-- params: bytes, traffic_limit, limit_result, attempt_id, gateway_id
-- Compete with worker submissions on the same row. A refused write
-- consumes no bytes and commits the failure together with revocation.
update capture_attempt set
    downloaded = case
        when downloaded + $1::bigint <= $2::bigint then downloaded + $1::bigint
        else downloaded
    end,
    revoked = downloaded + $1::bigint > $2::bigint,
    result = case when downloaded + $1::bigint > $2::bigint then $3::bytea end,
    result_submitted_at = case when downloaded + $1::bigint > $2::bigint then clock_timestamp() end
where
    attempt_id = $4 and gateway_id = $5::text
    and result is null and not revoked and reserved and deadline > clock_timestamp()
returning revoked;
