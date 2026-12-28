DROP TABLE experiment_course_replacement_operations;
DROP TABLE course_chat_bindings;

ALTER TABLE pages DROP CONSTRAINT pages_course_id_id_unique;
ALTER TABLE chats DROP CONSTRAINT chats_id_user_unique;
ALTER TABLE messages DROP COLUMN error_code;

ALTER TABLE courses DROP COLUMN first_used_at, DROP COLUMN usage_state;
ALTER TABLE experiments DROP COLUMN first_activated_at, DROP COLUMN activation_history_state;
DROP TYPE course_usage_state;
DROP TYPE experiment_activation_history_state;
