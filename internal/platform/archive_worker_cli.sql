INSERT INTO migration_archive SELECT 'container_cli_installs', json_object(
    'container_id',container_id, 'command_path',command_path, 'directory',directory) FROM container_cli_installs;
DROP TABLE container_cli_installs;

INSERT INTO migration_archive SELECT 'member_cli_configs', json_object(
    'username',username, 'member_id',member_id, 'server',server,
    'command_path',command_path) FROM member_cli_configs;
DROP TABLE member_cli_configs;
