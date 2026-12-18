INSERT INTO migration_archive SELECT 'snapshot_changes',
 json_object('job_id',job_id,'revision',revision,'path',path) FROM snapshot_changes;
DROP TABLE snapshot_changes;

INSERT INTO migration_archive SELECT 'directory_analyses',
 json_object('job_id',job_id,'revision',revision,'directory_analyses',json_extract(metadata,'$.directory_analyses'))
 FROM snapshot_records WHERE json_type(metadata,'$.directory_analyses') IS NOT NULL;
UPDATE snapshot_records SET metadata=json_remove(metadata,'$.directory_analyses')
 WHERE json_type(metadata,'$.directory_analyses') IS NOT NULL;
