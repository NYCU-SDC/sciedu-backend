package question

import "errors"

var errInvalidQuestionPayload = errors.New("invalid question payload")

var errInvalidAnswerPayload = errors.New("invalid answer payload")

var errDuplicateAnswer = errors.New("answer already submitted for this experiment and question")

var errQuestionReferenced = errors.New("question is still referenced by another resource")

var errQuestionHasSubmissions = errors.New("question has persisted submissions")

var errQuestionUpdateReferenced = errors.New("cannot update a referenced question until course protection and revision can be checked")
var errQuestionProtectedCourse = errors.New("question is referenced by a non-editable course")

var errQuestionUpdateCorrectAnswer = errors.New("question update would invalidate its stored correct answer")

var errInvalidCorrectAnswerPayload = errors.New("invalid correct answer payload")
