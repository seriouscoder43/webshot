-- name: SetCapturePodUID :execrows
-- params: pod_uid, attempt_id
update capture_attempt set pod_uid = $1::text
where attempt_id = $2 and (pod_uid is null or pod_uid = $1::text);
