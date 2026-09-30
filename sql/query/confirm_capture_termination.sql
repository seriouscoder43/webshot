update capture_attempt set terminated = true
where job_id = $1;
