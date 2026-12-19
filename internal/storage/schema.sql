CREATE TABLE owners (container_id TEXT PRIMARY KEY, owner TEXT NOT NULL);
CREATE UNIQUE INDEX owners_one_container ON owners(owner) WHERE owner<>'';
