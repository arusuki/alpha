INSERT INTO migration_archive SELECT 'member_cli_sync', json_object(
    'member_id',member_id, 'node_id',node_id, 'state',state,
    'error',error, 'updated_at',json(printf('%!.17g',updated_at)), 'generation',generation) FROM member_cli_sync;
DROP TABLE member_cli_sync;

INSERT INTO migration_archive SELECT 'chat_cli_settings', json_object(
    'id',id, 'revision',revision, 'server',server,
    'command_path',command_path) FROM chat_cli_settings;
DROP TABLE chat_cli_settings;
