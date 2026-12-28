DROP FUNCTION retire_content(uuid);
DROP TRIGGER lock_page_media_for_delete ON pages;
DROP FUNCTION lock_page_media_for_delete();
DROP TRIGGER track_media_page_block ON page_blocks;
DROP TRIGGER guard_media_page_block_attachment ON page_blocks;
DROP FUNCTION track_media_page_block();
DROP FUNCTION guard_media_page_block_attachment();
DROP TABLE media_resource_lifecycle;
