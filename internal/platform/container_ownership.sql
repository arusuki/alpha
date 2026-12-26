CREATE VIEW managed_containers AS
 SELECT c.id,c.endpoint,c.daemon,c.name,o.owner,c.spec,c.fingerprint,c.origin,c.gate,c.initialized,c.created_at
 FROM container_records c JOIN owners o ON o.container_id=c.id;

CREATE TRIGGER managed_stable_id BEFORE UPDATE OF id ON container_records
 WHEN NEW.id IS NOT OLD.id
 BEGIN SELECT RAISE(ABORT,'接管容器 ID 不可更改'); END;

CREATE TRIGGER managed_owner_required BEFORE INSERT ON container_records
 WHEN NOT EXISTS(SELECT 1 FROM owners WHERE container_id=NEW.id)
 BEGIN SELECT RAISE(ABORT,'接管容器缺少归属记录'); END;

CREATE TRIGGER owner_keep_managed BEFORE DELETE ON owners
 WHEN EXISTS(SELECT 1 FROM container_records WHERE id=OLD.container_id)
 BEGIN SELECT RAISE(ABORT,'请先解除容器接管'); END;

CREATE TRIGGER owner_stable_id BEFORE UPDATE OF container_id ON owners
 WHEN NEW.container_id IS NOT OLD.container_id
 BEGIN SELECT RAISE(ABORT,'容器 ID 不可更改'); END;

CREATE TRIGGER owner_insert BEFORE INSERT ON owners BEGIN
 SELECT RAISE(ABORT,'已有容器归属记录，请原地更新')
 WHERE EXISTS(SELECT 1 FROM owners WHERE container_id=NEW.container_id OR (NEW.owner<>'' AND owner=NEW.owner));
 SELECT RAISE(ABORT,'容器已领养，请先回收使用者资源')
 WHERE EXISTS(SELECT 1 FROM member_container_slots WHERE deleted=0 AND container_id=NEW.container_id AND username<>NEW.owner);
END;

CREATE TRIGGER owner_change BEFORE UPDATE OF owner ON owners WHEN OLD.owner<>NEW.owner BEGIN
 SELECT RAISE(ABORT,'容器已领养，请先回收使用者资源')
 WHERE EXISTS(SELECT 1 FROM member_container_slots WHERE deleted=0 AND container_id=OLD.container_id AND username<>NEW.owner);
END;
CREATE TRIGGER service_mount_owner BEFORE UPDATE OF owner ON owners WHEN OLD.owner<>NEW.owner BEGIN
 SELECT RAISE(ABORT,'请先在节点服务中取消此容器的服务挂载，再修改使用者')
 WHERE EXISTS(SELECT 1 FROM node_service_mounts WHERE container_id=OLD.container_id);
END;
CREATE TRIGGER link_guard_owner BEFORE UPDATE OF owner ON owners WHEN OLD.owner<>NEW.owner BEGIN
 SELECT RAISE(ABORT,'请先退出容器互联再更改归属')
 WHERE EXISTS(SELECT 1 FROM link_claims WHERE container=OLD.container_id);
END;
CREATE TRIGGER link_guard_release BEFORE DELETE ON container_records WHEN EXISTS(SELECT 1 FROM link_claims WHERE container=OLD.id)
 BEGIN SELECT RAISE(ABORT,'请先退出容器互联再解除接管'); END;
