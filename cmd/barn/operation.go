package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/linuxvm"
)

type operationContextKey struct{}

func operationContext(parent context.Context) (context.Context, string, error) {
	if id, ok := parent.Value(operationContextKey{}).(string); ok {
		return parent, id, nil
	}
	id, err := identity.NewUUID()
	if err != nil {
		return parent, "", err
	}
	return context.WithValue(parent, operationContextKey{}, id), id, nil
}

// Reuse the bounded event log before there is a deployment. Record phases and
// classifications only: setup argv, proxy URLs and authentication data do not
// belong in an automatically persisted trace.
func recordOperationPhase(parent context.Context, id, action, phase string, err error, stderr io.Writer) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), lifecycleEventTimeout)
	defer cancel()
	level, message := "info", ""
	if err != nil {
		level, message = "error", "operation failed; command output contains the cause"
		var typed typedCommandError
		if errors.As(err, &typed) {
			message = fmt.Sprintf("exit_code=%d category=%s", typed.exitCode(), typed.commandFailure().Error)
		}
		if errors.Is(err, ErrCancelled) || errors.Is(err, context.Canceled) {
			level, phase, message = "warn", "cancelled", "interrupted"
		}
	}
	if recordErr := linuxvm.RecordOperationEvent(ctx, id, action, phase, level, message); recordErr != nil {
		debugf(stderr, "operation_id=%s: could not save %s/%s event: %v", id, action, phase, recordErr)
	}
}
