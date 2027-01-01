-- Run as the shared-state database owner after migrations. Create the login
-- role and its authentication outside this file; it must own no schema/tables.
grant usage on schema public to webshot_egress;
grant select on host_allowlist, host_denylist, capture_attempt to webshot_egress;
grant update (
    gateway_id, downloaded, revoked, result, result_submitted_at
) on capture_attempt to webshot_egress;

grant select on webshot_schema_contract to webshot_egress;
