INSERT INTO migration_archive SELECT 'settings',json_object('id',id,'analysis_user_id',analysis_user_id,'value',value) FROM settings;
INSERT INTO migration_archive SELECT 'jobs',json_object('id',id,'analysis_user_id',analysis_user_id,
'analysis_status',analysis_status,'analysis_error',analysis_error,'config',config) FROM jobs
WHERE analysis_user_id<>'' OR analysis_status<>'' OR analysis_error<>'' OR json_type(config,'$.auto_agent_analyze') IS NOT NULL;
UPDATE settings SET value=json_remove(value,'$.auto_agent_analyze') WHERE json_type(value,'$.auto_agent_analyze') IS NOT NULL;
UPDATE jobs SET config=json_remove(config,'$.auto_agent_analyze') WHERE json_type(config,'$.auto_agent_analyze') IS NOT NULL;
ALTER TABLE settings DROP COLUMN analysis_user_id;
ALTER TABLE jobs DROP COLUMN analysis_user_id;
ALTER TABLE jobs DROP COLUMN analysis_status;
ALTER TABLE jobs DROP COLUMN analysis_error;
