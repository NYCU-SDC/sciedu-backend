-- name: VisibleContent :one
SELECT c.* FROM contents c
WHERE c.id = sqlc.arg(id) AND c.type = sqlc.arg(content_type) AND (
    (sqlc.arg(management)::boolean AND (
        c.legacy_shared OR c.creator_id = sqlc.arg(actor_id)::uuid
        OR EXISTS (SELECT 1 FROM page_blocks b WHERE b.content_id = c.id)
    ))
    OR EXISTS (
        SELECT 1 FROM page_blocks b
        JOIN pages p ON p.id = b.page_id
        JOIN courses co ON co.id = p.course_id AND co.status = 'PUBLISHED'
        JOIN experiment_courses ec ON ec.course_id = co.id
        JOIN experiments e ON e.id = ec.experiment_id
        JOIN experiment_participants ep ON ep.experiment_id = e.id
        WHERE b.content_id = c.id AND e.id = sqlc.arg(experiment_id)::uuid
          AND ep.user_id = sqlc.arg(actor_id)::uuid AND e.status = 'ACTIVE'
          AND e.scheduled_start_at <= CURRENT_TIMESTAMP AND CURRENT_TIMESTAMP < e.scheduled_end_at
    )
);
