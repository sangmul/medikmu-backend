package service

import "errors"

// domainForbidden is returned when there is no signed-in user. The routes already require a token, so this only guards
// service callers that pass an empty principal.
var domainForbidden = errors.New("forbidden")

// ErrForbidden is the exported form, for handlers.
var ErrForbidden = domainForbidden
