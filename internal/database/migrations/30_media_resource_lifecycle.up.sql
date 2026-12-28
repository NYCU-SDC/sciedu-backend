CREATE TABLE media_resource_lifecycle (
    content_id uuid PRIMARY KEY REFERENCES contents(id) ON DELETE CASCADE,
    orphaned_at timestamptz NOT NULL,
    retired_at timestamptz
);

-- MEDIA has no contextTextIds references. This barrier covers all existing
-- PageBlock writers, including cascaded removal when a Page is deleted.
CREATE FUNCTION track_media_page_block() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_id uuid;
DECLARE new_id uuid;
BEGIN
    IF TG_OP <> 'INSERT' THEN old_id := OLD.content_id; END IF;
    IF TG_OP <> 'DELETE' THEN new_id := NEW.content_id; END IF;
    IF old_id IS NOT DISTINCT FROM new_id THEN RETURN NULL; END IF;

    PERFORM id FROM contents WHERE type = 'MEDIA' AND id IN (old_id, new_id)
    ORDER BY id FOR UPDATE;

    IF EXISTS (SELECT 1 FROM media_resource_lifecycle
               WHERE content_id = new_id AND retired_at IS NOT NULL) THEN
        RAISE foreign_key_violation USING MESSAGE = 'retired media cannot be attached',
            TABLE = 'page_blocks', CONSTRAINT = 'page_blocks_content_id_fkey';
    END IF;
    DELETE FROM media_resource_lifecycle WHERE content_id = new_id;
    IF EXISTS (SELECT 1 FROM contents WHERE id = old_id AND type = 'MEDIA')
       AND NOT EXISTS (SELECT 1 FROM page_blocks WHERE content_id = old_id) THEN
        INSERT INTO media_resource_lifecycle (content_id, orphaned_at)
        VALUES (old_id, clock_timestamp()) ON CONFLICT (content_id) DO NOTHING;
    END IF;
    RETURN NULL;
END;
$$;

-- Lock the parent before taking any media lock. Updates and deletes through
-- the legacy Block queries already lock the parent before the Block row.
CREATE FUNCTION guard_media_page_block_attachment() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_id uuid;
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM id FROM pages WHERE id = NEW.page_id FOR UPDATE;
        IF NOT FOUND THEN
            RAISE foreign_key_violation USING MESSAGE = 'page no longer exists',
                TABLE = 'page_blocks', CONSTRAINT = 'page_blocks_page_id_fkey';
        END IF;
    END IF;
    IF TG_OP = 'UPDATE' THEN old_id := OLD.content_id; END IF;
    IF old_id IS DISTINCT FROM NEW.content_id THEN
        PERFORM id FROM contents WHERE type = 'MEDIA' AND id IN (old_id, NEW.content_id)
        ORDER BY id FOR UPDATE;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_media_page_block_attachment
BEFORE INSERT OR UPDATE OF content_id ON page_blocks
FOR EACH ROW EXECUTE FUNCTION guard_media_page_block_attachment();

-- The DELETE has locked the Page. Acquire its complete media lock set in
-- UUID order before the FK cascade fires per-block lifecycle triggers.
CREATE FUNCTION lock_page_media_for_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM c.id FROM contents c WHERE c.type = 'MEDIA' AND EXISTS (
        SELECT 1 FROM page_blocks b WHERE b.page_id = OLD.id AND b.content_id = c.id
    ) ORDER BY c.id FOR UPDATE OF c;
    RETURN OLD;
END;
$$;

CREATE TRIGGER lock_page_media_for_delete
BEFORE DELETE ON pages
FOR EACH ROW EXECUTE FUNCTION lock_page_media_for_delete();

CREATE TRIGGER track_media_page_block
AFTER INSERT OR UPDATE OF content_id OR DELETE ON page_blocks
FOR EACH ROW EXECUTE FUNCTION track_media_page_block();

CREATE FUNCTION retire_content(target uuid) RETURNS text LANGUAGE plpgsql AS $$
DECLARE kind content_type;
DECLARE retired_time timestamptz;
BEGIN
    SELECT type INTO kind FROM contents WHERE id = target FOR UPDATE;
    IF NOT FOUND THEN RETURN 'missing'; END IF;
    IF EXISTS (SELECT 1 FROM media_resource_lifecycle
               WHERE content_id = target AND retired_at IS NOT NULL) THEN
        RETURN 'missing';
    END IF;
    IF EXISTS (SELECT 1 FROM page_blocks WHERE content_id = target) THEN
        RETURN 'referenced';
    END IF;
    -- TEXT remains fail-closed until authoritative context references and
    -- their writer barrier are part of the same transaction.
    IF kind <> 'MEDIA' THEN RETURN 'unverified'; END IF;

    retired_time := clock_timestamp();
    INSERT INTO media_resource_lifecycle (content_id, orphaned_at, retired_at)
    VALUES (target, retired_time, retired_time)
    ON CONFLICT (content_id) DO UPDATE SET retired_at = EXCLUDED.retired_at;
    RETURN 'retired';
END;
$$;
