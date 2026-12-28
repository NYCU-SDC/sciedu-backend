-- Keep the page JSON as the source of truth. Index the reverse relation for ACLs,
-- deletion checks and copies, including pages saved before this migration.
CREATE TABLE page_context_texts (
    page_id uuid NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    text_content_id uuid NOT NULL REFERENCES contents(id),
    PRIMARY KEY (page_id, text_content_id)
);
CREATE INDEX page_context_texts_content_idx ON page_context_texts(text_content_id);
ALTER TABLE idempotency_records ADD COLUMN pending_content_ids uuid[] NOT NULL DEFAULT '{}';
CREATE INDEX pending_content_ids_idx ON idempotency_records USING gin(pending_content_ids)
    WHERE status = 'IN_PROGRESS';

-- Serialize publishing a pending save with the collector's final reference scan.
CREATE FUNCTION lock_pending_contents() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM id FROM contents WHERE id = ANY(NEW.pending_content_ids) ORDER BY id FOR UPDATE;
    RETURN NEW;
END;
$$;
CREATE TRIGGER lock_pending_contents AFTER INSERT ON idempotency_records
FOR EACH ROW WHEN (cardinality(NEW.pending_content_ids) > 0) EXECUTE FUNCTION lock_pending_contents();

CREATE FUNCTION sync_page_context_texts() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ids uuid[];
BEGIN
    SELECT ARRAY(SELECT DISTINCT value::uuid FROM jsonb_array_elements_text(
        NULLIF(NEW.presentation->'contextTextIds', 'null'::jsonb))) INTO ids;
    PERFORM id FROM contents WHERE id = ANY(ids) OR id IN
        (SELECT text_content_id FROM page_context_texts WHERE page_id = NEW.id)
        ORDER BY id FOR UPDATE;
    DELETE FROM page_context_texts WHERE page_id = NEW.id AND NOT (text_content_id = ANY(ids));
    INSERT INTO page_context_texts SELECT NEW.id, unnest(ids) ON CONFLICT DO NOTHING;
    RETURN NULL;
END;
$$;
CREATE TRIGGER sync_page_context_texts AFTER INSERT OR UPDATE OF presentation ON pages
FOR EACH ROW EXECUTE FUNCTION sync_page_context_texts();

-- Both reference paths share a content row lock with retirement. A fresh query
-- after waiting sees any retirement committed by a concurrent transaction.
CREATE FUNCTION track_text_reference() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior uuid;
DECLARE incoming uuid;
BEGIN
    IF TG_TABLE_NAME = 'page_blocks' THEN
        IF TG_OP <> 'INSERT' THEN prior := OLD.content_id; END IF;
        IF TG_OP <> 'DELETE' THEN incoming := NEW.content_id; END IF;
    ELSE
        IF TG_OP <> 'INSERT' THEN prior := OLD.text_content_id; END IF;
        IF TG_OP <> 'DELETE' THEN incoming := NEW.text_content_id; END IF;
    END IF;
    IF prior IS NOT DISTINCT FROM incoming THEN RETURN NULL; END IF;
    PERFORM id FROM contents WHERE type = 'TEXT' AND id IN (prior, incoming)
        ORDER BY id FOR UPDATE;
    IF incoming IS NOT NULL AND TG_TABLE_NAME = 'page_context_texts' AND NOT EXISTS
        (SELECT 1 FROM contents WHERE id = incoming AND type = 'TEXT') THEN
        RAISE foreign_key_violation USING MESSAGE = 'context requires text';
    END IF;
    IF EXISTS (SELECT 1 FROM contents WHERE id = incoming AND type = 'TEXT') THEN
        IF EXISTS (SELECT 1 FROM media_resource_lifecycle WHERE content_id = incoming AND retired_at IS NOT NULL) THEN
            RAISE foreign_key_violation USING MESSAGE = 'retired text cannot be attached',
                CONSTRAINT = 'page_blocks_content_id_fkey';
        END IF;
        DELETE FROM media_resource_lifecycle WHERE content_id = incoming;
    END IF;
    IF EXISTS (SELECT 1 FROM contents WHERE id = prior AND type = 'TEXT')
        AND NOT EXISTS (SELECT 1 FROM page_blocks WHERE content_id = prior)
        AND NOT EXISTS (SELECT 1 FROM page_context_texts WHERE text_content_id = prior) THEN
        INSERT INTO media_resource_lifecycle(content_id, orphaned_at)
            VALUES (prior, clock_timestamp()) ON CONFLICT DO NOTHING;
    END IF;
    RETURN NULL;
END;
$$;
-- Lock before the FK check takes KEY SHARE, avoiding concurrent upgrades
-- when different courses attach the same text through legacy block endpoints.
CREATE FUNCTION lock_block_text() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior uuid;
BEGIN
    IF TG_OP = 'UPDATE' THEN prior := OLD.content_id; END IF;
    IF prior IS DISTINCT FROM NEW.content_id THEN
        PERFORM id FROM contents WHERE type = 'TEXT' AND id IN (prior, NEW.content_id)
            ORDER BY id FOR UPDATE;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER lock_block_text BEFORE INSERT OR UPDATE OF content_id ON page_blocks
FOR EACH ROW EXECUTE FUNCTION lock_block_text();

CREATE TRIGGER track_context_reference AFTER INSERT OR DELETE ON page_context_texts
FOR EACH ROW EXECUTE FUNCTION track_text_reference();
CREATE TRIGGER track_block_text_reference AFTER INSERT OR UPDATE OF content_id OR DELETE ON page_blocks
FOR EACH ROW EXECUTE FUNCTION track_text_reference();

INSERT INTO page_context_texts
SELECT DISTINCT p.id, ref.value::uuid FROM pages p
CROSS JOIN LATERAL jsonb_array_elements_text(NULLIF(p.presentation->'contextTextIds','null'::jsonb)) ref;
