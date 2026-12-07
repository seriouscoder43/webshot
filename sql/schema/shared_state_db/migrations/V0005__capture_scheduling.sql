alter table capture_attempt alter column deadline drop not null;
update webshot_schema_contract set version = 2;
