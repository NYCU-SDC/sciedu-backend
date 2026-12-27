DROP TRIGGER protect_linked_course_resource ON experiment_courses;
DROP FUNCTION protect_linked_course_resource();
DROP TRIGGER record_experiment_resource_usage ON experiments;
DROP FUNCTION record_experiment_resource_usage();
DROP TRIGGER init_course_resource_state ON courses;
DROP FUNCTION init_course_resource_state();
DROP TABLE experiment_resource_usage;
DROP TABLE course_resource_state;
