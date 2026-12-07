update capture_attempt set pod_uid = $2
where job_id = $1 and (pod_uid is null or pod_uid = $2);
