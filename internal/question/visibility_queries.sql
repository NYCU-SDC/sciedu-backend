-- name: ReadVisibleQuestionProjections :many
SELECT q.id, q.type, q.content,
       COALESCE((
           SELECT jsonb_agg(jsonb_build_object('id', o.id, 'label', o.label, 'content', o.content) ORDER BY o.label)
           FROM options o WHERE o.question_id = q.id AND q.type = 'CHOICE'
       ), '[]'::jsonb)::jsonb AS options
FROM questions q
WHERE (sqlc.narg(id)::uuid IS NULL OR q.id = sqlc.narg(id)::uuid)
  AND (sqlc.arg(management)::boolean OR EXISTS (
        SELECT 1 FROM page_blocks b
        JOIN pages p ON p.id = b.page_id
        JOIN courses co ON co.id = p.course_id AND co.status = 'PUBLISHED'
        JOIN experiment_courses ec ON ec.course_id = co.id
        JOIN experiments e ON e.id = ec.experiment_id
        JOIN experiment_participants ep ON ep.experiment_id = e.id
        WHERE b.question_id = q.id AND e.id = sqlc.arg(experiment_id)::uuid
          AND ep.user_id = sqlc.arg(actor_id)::uuid AND e.status = 'ACTIVE'
          AND e.scheduled_start_at <= CURRENT_TIMESTAMP AND CURRENT_TIMESTAMP < e.scheduled_end_at
    ))
ORDER BY q.id;
