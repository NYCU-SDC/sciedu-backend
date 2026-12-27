package resourcecreate

import (
	"encoding/json"
	"errors"
	"net/http"

	"sciedu-backend/internal/auth"

	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	problemutil "github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/google/uuid"
)

var errInvalidKey = errors.New("idempotency key must be a uuid")

// ScopeFromRequest must be called behind the endpoint's authorization guard.
func ScopeFromRequest(r *http.Request) (Scope, error) {
	actor, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		return Scope{}, handlerutil.ErrUnauthorized
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		return Scope{}, errInvalidKey
	}
	key, err := uuid.Parse(keys[0])
	if err != nil || len(keys[0]) != 36 {
		return Scope{}, errInvalidKey
	}
	return Scope{Actor: actor, Method: r.Method, Path: r.URL.Path, Key: key}, nil
}

func Problem(err error) problemutil.Problem {
	var kind string
	switch {
	case errors.Is(err, errAcquireTimeout):
		return problemutil.Problem{Title: "Service Unavailable", Status: http.StatusServiceUnavailable,
			Type: "https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/503", Detail: errAcquireTimeout.Error()}
	case errors.Is(err, errInvalidKey):
		return problemutil.NewValidateProblem(err.Error())
	case errors.Is(err, errKeyReused):
		kind = "IDEMPOTENCY_KEY_REUSED"
	case errors.Is(err, errInProgress):
		kind = "REQUEST_IN_PROGRESS"
	default:
		return problemutil.Problem{}
	}
	return problemutil.Problem{
		Status: http.StatusConflict, Title: "Conflict",
		Type: "urn:sciedu:problem:" + kind, Detail: err.Error(),
	}
}

func Created(body any) (Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return Response{}, err
	}
	return Response{Status: http.StatusCreated, Body: data}, nil
}

func WriteResponse(w http.ResponseWriter, response Response) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(response.Status))
	_, _ = w.Write(response.Body)
}
