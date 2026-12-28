INSERT INTO course_retired_ids(course_id,retired_id)
SELECT course_id,id FROM document_identity WHERE retired ON CONFLICT DO NOTHING;
DROP TRIGGER track_block_identity ON page_blocks;
DROP TRIGGER track_page_identity ON pages;
DROP FUNCTION track_block_identity();
DROP FUNCTION track_page_identity();
DROP FUNCTION presentation_ids(jsonb);
DROP TABLE document_identity;
