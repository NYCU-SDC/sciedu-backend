package course

import "errors"

var errInvalidCoursePayload = errors.New("invalid course payload")

// ErrEditorDocumentRequired is returned when a legacy metadata edit targets a
// course that has adopted the v2 document model; edit it through the editor.
var ErrEditorDocumentRequired = errors.New("editor document required")
