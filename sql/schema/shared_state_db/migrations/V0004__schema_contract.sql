CREATE TABLE webshot_schema_contract (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), version integer NOT NULL
);
INSERT INTO webshot_schema_contract (version) VALUES (1);
