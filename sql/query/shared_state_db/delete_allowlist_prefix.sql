-- name: DeleteAllowlistPrefix :exec
-- params: prefix
delete from host_allowlist
where prefix_key = $1;
