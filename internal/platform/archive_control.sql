INSERT INTO migration_archive SELECT 'assistant_sessions', json_object(
    'id',id, 'user_id',user_id, 'title',title,
    'data',data, 'messages',messages, 'created_at',json(printf('%!.17g',created_at)),
    'updated_at',json(printf('%!.17g',updated_at))) FROM assistant_sessions;
DROP TABLE assistant_sessions;

INSERT INTO migration_archive SELECT 'assistant_memories', json_object(
    'user_id',user_id, 'data',data, 'updated_at',json(printf('%!.17g',updated_at))) FROM assistant_memories;
DROP TABLE assistant_memories;

INSERT INTO migration_archive SELECT 'assistant_settings', json_object(
    'id',id, 'value',value, 'secrets_ciphertext',secrets_ciphertext,
    'revision',revision) FROM assistant_settings;
DROP TABLE assistant_settings;
