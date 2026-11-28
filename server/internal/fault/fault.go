package fault

import "errors"

type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string           { return e.Code }
func New(status int, code string) *Error { return &Error{status, code, code} }

var Unauthorized = New(401, "unauthorized")
var NotFound = New(404, "not_found")
var Conflict = New(409, "version_conflict")
var Invalid = New(422, "invalid_request")
var Limited = New(429, "resource_exhausted")

func Public(err error) (int, string, string) {
	var e *Error
	if errors.As(err, &e) {
		return e.Status, e.Code, e.Message
	}
	return 503, "dependency_unavailable", "dependency unavailable"
}
