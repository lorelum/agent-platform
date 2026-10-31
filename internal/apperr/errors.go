package apperr

import (
	"errors"
	"fmt"
)

var (
	ErrNotFound            = errors.New("storage: not found")
	ErrConflict            = errors.New("storage: conflict")
	ErrInvalid             = errors.New("storage: invalid")
	ErrLimit               = errors.New("storage: limit reached")
	ErrOperationBusy       = fmt.Errorf("worker operation busy: %w", ErrConflict)
	ErrConfirmationExpired = fmt.Errorf("assembly confirmation expired: %w", ErrConflict)
)

type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }
