DROP TRIGGER inherit_course_usage ON experiment_courses;
DROP FUNCTION inherit_course_usage();
DROP TRIGGER freeze_course_usage ON experiments;
DROP FUNCTION freeze_course_usage();

-- Drain preexisting writers and keep the backfill and trigger installation
-- atomic. Readers may continue.
LOCK TABLE experiments, courses, experiment_courses IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE course_resource_state (
    course_id uuid PRIMARY KEY REFERENCES courses(id) ON DELETE CASCADE,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version IN (1, 2)),
    usage_state text NOT NULL DEFAULT 'NEVER_USED'
        CHECK (usage_state IN ('NEVER_USED', 'UNKNOWN', 'USED'))
);

CREATE TABLE experiment_resource_usage (
    experiment_id uuid PRIMARY KEY REFERENCES experiments(id) ON DELETE CASCADE,
    usage_state text NOT NULL CHECK (usage_state IN ('NEVER_USED', 'UNKNOWN', 'USED'))
);

INSERT INTO experiment_resource_usage
SELECT id, CASE WHEN status = 'ACTIVE' THEN 'USED' ELSE 'UNKNOWN' END
FROM experiments;

INSERT INTO course_resource_state (course_id, usage_state)
SELECT c.id, CASE WHEN EXISTS (
    SELECT 1 FROM experiment_courses ec
    JOIN experiment_resource_usage e ON e.experiment_id = ec.experiment_id
    WHERE ec.course_id = c.id AND e.usage_state = 'USED'
) THEN 'USED' ELSE 'UNKNOWN' END
FROM courses c;

CREATE FUNCTION init_course_resource_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO course_resource_state (course_id) VALUES (NEW.id);
    RETURN NEW;
END;
$$;

CREATE TRIGGER init_course_resource_state
AFTER INSERT ON courses FOR EACH ROW EXECUTE FUNCTION init_course_resource_state();

CREATE FUNCTION record_experiment_resource_usage() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'ACTIVE' THEN
        -- The experiment write already holds its row lock. Take Course locks
        -- before examining or changing resource protection state.
        PERFORM c.id FROM courses c JOIN experiment_courses ec ON ec.course_id = c.id
        WHERE ec.experiment_id = NEW.id ORDER BY c.id FOR UPDATE OF c;
        INSERT INTO experiment_resource_usage VALUES (NEW.id, 'USED')
        ON CONFLICT (experiment_id) DO UPDATE SET usage_state = 'USED';
        UPDATE course_resource_state s SET usage_state = 'USED'
        FROM experiment_courses ec
        WHERE ec.experiment_id = NEW.id AND ec.course_id = s.course_id;
    ELSIF TG_OP = 'INSERT' THEN
        INSERT INTO experiment_resource_usage VALUES (NEW.id, 'NEVER_USED');
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER record_experiment_resource_usage
AFTER INSERT OR UPDATE OF status ON experiments
FOR EACH ROW EXECUTE FUNCTION record_experiment_resource_usage();

CREATE FUNCTION protect_linked_course_resource() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE experiment_usage text;
BEGIN
    PERFORM id FROM experiments WHERE id = NEW.experiment_id FOR UPDATE;
    PERFORM id FROM courses WHERE id = NEW.course_id FOR UPDATE;
    SELECT usage_state INTO experiment_usage FROM experiment_resource_usage
    WHERE experiment_id = NEW.experiment_id;
    UPDATE course_resource_state SET usage_state = CASE
        WHEN experiment_usage = 'USED' THEN 'USED'
        WHEN usage_state = 'NEVER_USED' THEN 'UNKNOWN'
        ELSE usage_state END
    WHERE course_id = NEW.course_id AND experiment_usage IS DISTINCT FROM 'NEVER_USED';
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_linked_course_resource
BEFORE INSERT OR UPDATE OF experiment_id, course_id ON experiment_courses
FOR EACH ROW EXECUTE FUNCTION protect_linked_course_resource();



UPDATE course_resource_state s SET revision=c.revision, schema_version=CASE WHEN c.presentation IS NULL THEN 1 ELSE 2 END,
 usage_state=CASE WHEN c.usage_state='UNCONFIRMED' THEN 'UNKNOWN' ELSE c.usage_state::text END
FROM courses c WHERE c.id=s.course_id;
UPDATE experiment_resource_usage u SET usage_state=CASE e.activation_history_state
 WHEN 'ACTIVATED' THEN 'USED' WHEN 'NEVER_ACTIVATED' THEN 'NEVER_USED' ELSE 'UNKNOWN' END
FROM experiments e WHERE e.id=u.experiment_id;
