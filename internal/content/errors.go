package content

import "errors"

var errInvalidContentPayload = errors.New("invalid content payload")
var errMediaContentTooLarge = errors.New("media content exceeds size limit")
var errContentReferenced = errors.New("content is still referenced by another resource")
var errContentDeletionUnverified = errors.New("content retained until all resource references and unfinished operations can be checked")

var errContentPending = errors.New("an unfinished document save references this resource")
