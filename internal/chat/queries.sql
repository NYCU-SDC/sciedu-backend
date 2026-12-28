-- name: GetChat :one
SELECT * FROM chats
WHERE id = $1;
-- name: GetChatByUser :one
SELECT * FROM chats
WHERE id = $1 AND user_id = $2;
-- name: CreateChat :one
INSERT INTO chats (user_id, title)
VALUES ($1, $2)
RETURNING *;
-- name: UpdateChat :one
UPDATE chats
SET title = $2, updated_at = now()
WHERE id = $1
RETURNING *;
-- name: GetMessage :one
SELECT * FROM messages
WHERE id = $1;
-- name: GetMessageByUser :one
SELECT messages.* FROM messages
JOIN chats ON chats.id = messages.chat_id
WHERE messages.id = $1 AND chats.user_id = $2;
-- name: GetMessages :many
SELECT * FROM messages
WHERE chat_id = $1
ORDER BY created_at;
-- name: CreateMessage :one
INSERT INTO messages (chat_id, previous_id, content, role, status,created_at)
VALUES ($1, $2, $3, $4, $5,clock_timestamp())
RETURNING *;
-- name: UpdateMessage :one
UPDATE messages
SET content = $2, status = $3, agentic_data = $4, error_code = $5
WHERE id = $1
RETURNING *;
-- name: DeleteChat :execrows
DELETE FROM chats
WHERE id = $1 AND user_id = $2;
-- name: ListChatsByUser :many
SELECT * FROM chats
WHERE user_id = $1
ORDER BY updated_at DESC
LIMIT $2
OFFSET $3;
-- name: CountChatsByUser :one
SELECT COUNT(*) FROM chats
WHERE user_id = $1;

-- name: CourseChatBinding :one
SELECT chat_id FROM course_chat_bindings WHERE user_id=$1 AND experiment_id=$2 AND course_id=$3 AND page_id=$4;

-- name: BindCourseChat :exec
INSERT INTO course_chat_bindings (chat_id,user_id,experiment_id,course_id,page_id) VALUES ($1,$2,$3,$4,$5);

-- name: ChatScope :one
SELECT experiment_id,course_id,page_id FROM course_chat_bindings WHERE chat_id=$1 AND user_id=$2;

-- name: LockChatExperiment :one
SELECT status, (status='ACTIVE' AND scheduled_start_at <= clock_timestamp() AND scheduled_end_at > clock_timestamp())::boolean AS writable
FROM experiments WHERE id=$1 FOR UPDATE;

-- name: ChatPageSettings :one
SELECT c.preset_selection,c.preset_id FROM experiment_participants ep
JOIN experiment_courses ec ON ep.experiment_id=ec.experiment_id
JOIN courses c ON c.id=ec.course_id
JOIN pages p ON p.course_id=c.id
WHERE ep.user_id=sqlc.arg(user_id) AND ep.experiment_id=sqlc.arg(experiment_id) AND c.id=sqlc.arg(course_id) AND p.id=sqlc.arg(page_id)
AND c.status='PUBLISHED' AND p.presentation->>'chatEnabled'='true';

-- name: ChatUserIsStudent :one
SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND disabled_at IS NULL AND 'STUDENT'=ANY(roles));

-- name: ChatCourseVisible :one
SELECT EXISTS (
    SELECT 1 FROM experiment_participants ep
    JOIN experiment_courses ec USING (experiment_id)
    JOIN pages p ON p.course_id=ec.course_id
    WHERE ep.user_id=$1 AND ep.experiment_id=$2 AND ec.course_id=$3 AND p.id=$4
);

-- name: ReadChatExperiment :one
SELECT status, (status='ACTIVE' AND scheduled_start_at <= clock_timestamp() AND scheduled_end_at > clock_timestamp())::boolean AS writable
FROM experiments WHERE id=$1;
