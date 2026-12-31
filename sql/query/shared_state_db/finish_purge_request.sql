-- name: FinishPurgeRequest :exec
delete from purge_request
where id = $1;
