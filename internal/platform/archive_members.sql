INSERT INTO migration_archive SELECT 'member_assistant_sessions', json_object(
    'id',id, 'user_id',user_id, 'title',title,
    'data',data, 'messages',messages, 'created_at',json(printf('%!.17g',created_at)),
    'updated_at',json(printf('%!.17g',updated_at))) FROM member_assistant_sessions;
DROP TABLE member_assistant_sessions;

INSERT INTO migration_archive SELECT 'member_assistant_memories', json_object(
    'user_id',user_id, 'data',data, 'updated_at',json(printf('%!.17g',updated_at))) FROM member_assistant_memories;
DROP TABLE member_assistant_memories;
