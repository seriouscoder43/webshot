update capture_attempt set creation_requested = $2
where job_id = $1;
