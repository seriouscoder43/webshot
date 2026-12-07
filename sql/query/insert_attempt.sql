insert into capture_attempt (job_id, token) values ($1, $2)
on conflict (job_id) do nothing;
