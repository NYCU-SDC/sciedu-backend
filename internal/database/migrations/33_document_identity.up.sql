-- Keep identity independent of JSON order. A deleted page can no longer
-- participate in an FK, so retain its original owner until course deletion.
LOCK TABLE pages, page_blocks IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE document_identity (
    id UUID PRIMARY KEY,
    course_id UUID NOT NULL REFERENCES courses(id) ON DELETE CASCADE,
    page_id UUID NOT NULL,
    kind TEXT NOT NULL,
    retired BOOLEAN NOT NULL DEFAULT false
);
CREATE INDEX document_identity_page ON document_identity(page_id) WHERE NOT retired;
CREATE INDEX document_identity_course ON document_identity(course_id);

CREATE FUNCTION presentation_ids(doc jsonb) RETURNS SETOF uuid LANGUAGE sql IMMUTABLE AS $$
    SELECT (n->>'id')::uuid FROM jsonb_array_elements(doc->'nodes') n
    UNION ALL
    SELECT (c->>'id')::uuid FROM jsonb_array_elements(doc->'nodes') n,
        LATERAL jsonb_array_elements(n->'children') c
$$;

INSERT INTO document_identity
SELECT id,course_id,id,'page' FROM pages
UNION ALL
SELECT b.id,p.course_id,p.id,'block' FROM page_blocks b JOIN pages p ON b.page_id=p.id
UNION ALL
SELECT presentation_ids(presentation),course_id,id,'node' FROM pages;

INSERT INTO document_identity
SELECT retired_id,course_id,retired_id,'legacy',true FROM course_retired_ids
ON CONFLICT DO NOTHING;

CREATE FUNCTION track_page_identity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ids uuid[];
BEGIN
    IF TG_OP='DELETE' THEN
        UPDATE document_identity SET retired=true WHERE page_id=OLD.id AND NOT retired;
        RETURN OLD;
    END IF;
    IF TG_OP='INSERT' THEN
        INSERT INTO document_identity VALUES(NEW.id,NEW.course_id,NEW.id,'page');
    END IF;
    ids := ARRAY(SELECT presentation_ids(NEW.presentation));
    UPDATE document_identity SET retired=true
    WHERE page_id=NEW.id AND kind='node' AND NOT retired AND id<>ALL(ids);
    INSERT INTO document_identity
    SELECT n,NEW.course_id,NEW.id,'node' FROM unnest(ids) n
    WHERE NOT EXISTS (SELECT 1 FROM document_identity d WHERE d.id=n AND d.page_id=NEW.id AND d.kind='node' AND NOT retired)
    ORDER BY n;
    RETURN NEW;
END;
$$;
CREATE TRIGGER track_page_identity AFTER INSERT OR DELETE OR UPDATE OF presentation ON pages
FOR EACH ROW EXECUTE FUNCTION track_page_identity();

CREATE FUNCTION track_block_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        UPDATE document_identity SET retired=true WHERE id=OLD.id;
        RETURN OLD;
    END IF;
    INSERT INTO document_identity
    SELECT NEW.id,course_id,NEW.page_id,'block' FROM pages WHERE id=NEW.page_id;
    RETURN NEW;
END;
$$;
CREATE TRIGGER track_block_identity AFTER INSERT OR DELETE ON page_blocks
FOR EACH ROW EXECUTE FUNCTION track_block_identity();
