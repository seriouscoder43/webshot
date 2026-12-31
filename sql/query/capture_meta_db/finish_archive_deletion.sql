-- name: FinishArchiveDeletion :exec
delete from archive_deletion
where id = $1;
