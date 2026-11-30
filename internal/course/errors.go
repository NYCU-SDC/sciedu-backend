package course

import "errors"

var errInvalidCoursePayload = errors.New("invalid course payload")

// Returned when a legacy metadata edit targets a v2 course (edit via the editor).
var ErrEditorDocumentRequired = errors.New("editor document required")
