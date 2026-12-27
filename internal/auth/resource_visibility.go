package auth

import (
	"context"
	"errors"
	"fmt"

	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type ResourceReadScope struct {
	Actor      uuid.UUID
	Management bool
	Experiment uuid.UUID
}

type ResourceVisibility struct {
	Roles RoleQuerier
	// CurrentExperiment returns uuid.Nil for a student without an unambiguous current experiment.
	CurrentExperiment func(context.Context, uuid.UUID) (uuid.UUID, error)
}

func (v ResourceVisibility) Resolve(ctx context.Context) (ResourceReadScope, error) {
	actor, ok := UserIDFromContext(ctx)
	if !ok {
		return ResourceReadScope{}, handlerutil.ErrUnauthorized
	}
	roles, err := v.Roles.ActiveUserRoles(ctx, actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResourceReadScope{}, handlerutil.ErrUnauthorized
	}
	if err != nil {
		return ResourceReadScope{}, fmt.Errorf("load resource reader roles: %w", err)
	}
	scope := ResourceReadScope{Actor: actor}
	if hasAnyRole(roles, []Role{ADMIN, EXPERIMENTER}) {
		scope.Management = true
		return scope, nil
	}
	if !hasAnyRole(roles, []Role{STUDENT}) {
		return ResourceReadScope{}, handlerutil.ErrForbidden
	}
	scope.Experiment, err = v.CurrentExperiment(ctx, actor)
	return scope, err
}
