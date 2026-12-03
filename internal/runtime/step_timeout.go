package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A step's timeout (#149). It was parsed, stored and documented — "set a
// maximum wait time per step" — and nothing read it: a step waited as long as
// its connector let it, and on_error never saw a timeout.

// withStepTimeout returns ctx bounded by the step's timeout. A step without
// one gets ctx unchanged. Validate refuses a timeout that is not a positive
// duration, so one that does not parse here has no effect.
func withStepTimeout(ctx context.Context, step *flow.StepConfig) (context.Context, context.CancelFunc) {
	if step.Timeout == "" {
		return ctx, func() {}
	}
	d, err := time.ParseDuration(step.Timeout)
	if err != nil || d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// stepTiming remembers the context a step's call ran under.
type stepTiming struct {
	step *flow.StepConfig
	ctx  context.Context
}

// explain names the step's timeout as the cause of err when the step's own
// deadline ran out and the caller's (parent) had not — a request cancelled
// from outside is not the step's timeout.
func (t *stepTiming) explain(parent context.Context, err error) error {
	if t.step.Timeout == "" || !errors.Is(t.ctx.Err(), context.DeadlineExceeded) || parent.Err() != nil {
		return err
	}
	var already *StepTimeoutError
	if errors.As(err, &already) {
		return err
	}
	return &StepTimeoutError{Step: t.step.Name, Timeout: t.step.Timeout, Err: err}
}

// StepTimeoutError is a step that ran out of its timeout. It unwraps to the
// connector's error and matches context.DeadlineExceeded, so error handling
// that classifies timeouts sees one.
type StepTimeoutError struct {
	Step    string
	Timeout string
	Err     error
}

func (e *StepTimeoutError) Error() string {
	return fmt.Sprintf("step %s timed out after %s: %v", e.Step, e.Timeout, e.Err)
}

func (e *StepTimeoutError) Unwrap() []error { return []error{e.Err, context.DeadlineExceeded} }

// ValidateStepTimeouts refuses a step timeout that is not a positive duration.
func ValidateStepTimeouts(config *parser.Configuration) []error {
	if config == nil {
		return nil
	}
	var errs []error
	for _, f := range config.Flows {
		for _, step := range f.Steps {
			if step.Timeout == "" {
				continue
			}
			d, err := time.ParseDuration(step.Timeout)
			if err != nil || d <= 0 {
				errs = append(errs, fmt.Errorf("flow %q: step %q: timeout %q is not a positive duration (e.g. \"500ms\", \"10s\", \"2m\")", f.Name, step.Name, step.Timeout))
			}
		}
	}
	return errs
}
