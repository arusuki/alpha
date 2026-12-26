CREATE TABLE link_local (id INTEGER PRIMARY KEY CHECK(id=1), desired INTEGER NOT NULL, applied INTEGER NOT NULL, config TEXT NOT NULL, error TEXT NOT NULL);
INSERT INTO link_local VALUES(1,0,0,'','');
CREATE TABLE link_claims (container TEXT PRIMARY KEY REFERENCES container_records(id));
CREATE TABLE link_operations (id INTEGER PRIMARY KEY, revision INTEGER NOT NULL, at REAL NOT NULL, result TEXT NOT NULL);
