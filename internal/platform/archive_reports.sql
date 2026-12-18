DROP TRIGGER IF EXISTS agent_record_delete_guard;
DROP TRIGGER IF EXISTS agent_record_deleted;

INSERT INTO migration_archive SELECT 'agent_cleanup_entries', json_object(
    'id',id, 'cleanup_id',cleanup_id, 'path',path,
    'category',category, 'summary',summary, 'detail',detail,
    'status',status, 'error',error) FROM agent_cleanup_entries;
DROP TABLE agent_cleanup_entries;

INSERT INTO migration_archive SELECT 'agent_cleanups', json_object(
    'id',id, 'report_id',report_id, 'status',status,
    'error',error, 'created_at',json(printf('%!.17g',created_at)), 'updated_at',json(printf('%!.17g',updated_at))) FROM agent_cleanups;
DROP TABLE agent_cleanups;

INSERT INTO migration_archive SELECT 'agent_reports', json_object(
    'message_id',message_id, 'entries',entries) FROM agent_reports;
DROP TABLE agent_reports;

INSERT INTO migration_archive SELECT 'agent_messages', json_object(
    'id',id, 'session_id',session_id, 'role',role,
    'content',content, 'tool_name',tool_name, 'created_at',json(printf('%!.17g',created_at))) FROM agent_messages;
DROP TABLE agent_messages;

INSERT INTO migration_archive SELECT 'agent_sessions', json_object(
    'id',id, 'user_id',user_id, 'node_id',node_id,
    'title',title, 'status',status, 'created_at',json(printf('%!.17g',created_at)),
    'updated_at',json(printf('%!.17g',updated_at)), 'snapshot_id',snapshot_id, 'active_job_id',active_job_id,
    'error',error, 'provider',provider, 'model',model,
    'report_scope',report_scope, 'scheduled_job_id',scheduled_job_id) FROM agent_sessions;
DROP TABLE agent_sessions;
