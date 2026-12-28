CREATE TABLE link_local (id INTEGER PRIMARY KEY CHECK(id=1), desired INTEGER NOT NULL, applied INTEGER NOT NULL, config TEXT NOT NULL, error TEXT NOT NULL);
INSERT INTO link_local VALUES(1,0,0,'','');
CREATE TABLE link_claims (container TEXT PRIMARY KEY REFERENCES container_records(id));
CREATE TABLE link_operations (id INTEGER PRIMARY KEY, revision INTEGER NOT NULL, at REAL NOT NULL, result TEXT NOT NULL);

CREATE TABLE node_service_settings (
 name TEXT PRIMARY KEY CHECK(name IN ('tetragon','dram-bw','rootless-docker')),
 config TEXT NOT NULL CHECK(json_valid(config)),
 CHECK(name <> 'dram-bw' OR (
  json_type(config,'$.dram') IS 'object'
  AND json_extract(config,'$.dram.backend') IS NOT NULL
  AND json_extract(config,'$.dram.backend') IN ('amd-rome','auto','mock')
  AND json_type(config,'$.dram.interval_us') IS 'integer'
  AND json_extract(config,'$.dram.interval_us') BETWEEN 100 AND 10000000
  AND json_type(config,'$.dram.peak_gbps') IN ('integer','real')
  AND json_extract(config,'$.dram.peak_gbps') IS NOT NULL
  AND json_extract(config,'$.dram.peak_gbps') BETWEEN 0 AND 1000000
 ))
);
CREATE TABLE node_service_mounts (
 service TEXT NOT NULL DEFAULT 'rootless-docker' CHECK(service IN ('rootless-docker','dram-bw')),
 container_id TEXT NOT NULL, endpoint TEXT NOT NULL, daemon TEXT NOT NULL,
 owner TEXT NOT NULL, name TEXT NOT NULL, socket_path TEXT NOT NULL,
 error TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(endpoint,container_id,socket_path)
);
CREATE TRIGGER service_mount_release BEFORE DELETE ON container_records BEGIN
 SELECT RAISE(ABORT,'请先在节点服务中取消此容器的服务挂载，再删除或解除接管')
 WHERE EXISTS(SELECT 1 FROM node_service_mounts WHERE container_id=OLD.id);
END;
