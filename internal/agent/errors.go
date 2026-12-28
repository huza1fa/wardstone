package agent

import (
	"errors"
	"time"
)

// TransientError marks a provider failure that can succeed later without any
// change to the request, such as throttling, an outage, or a timeout.
type TransientError struct {
	Err error
	// RetryAfter is the provider's requested delay, or zero when unspecified.
	RetryAfter time.Duration
}

func (e *TransientError) Error() string             { return e.Err.Error() }
func (e *TransientError) Unwrap() error             { return e.Err }
func (e *TransientError) RetryDelay() time.Duration { return e.RetryAfter }

// InvalidOutputError marks a completed model call whose answer was unusable.
// Another call can succeed; the same answer never will.
type InvalidOutputError struct{ Err error }

func (e *InvalidOutputError) Error() string { return e.Err.Error() }
func (e *InvalidOutputError) Unwrap() error { return e.Err }

func InvalidOutput(err error) error {
	if err == nil {
		return nil
	}
	return &InvalidOutputError{Err: err}
}

func AsTransient(err error) (*TransientError, bool) {
	var transient *TransientError
	ok := errors.As(err, &transient)
	return transient, ok
}
