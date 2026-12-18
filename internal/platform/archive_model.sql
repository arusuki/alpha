INSERT INTO migration_archive SELECT 'agent_settings', json_object(
    'id',id, 'value',value, 'api_key_ciphertext',api_key_ciphertext,
    'revision',revision) FROM agent_settings;
DROP TABLE agent_settings;
