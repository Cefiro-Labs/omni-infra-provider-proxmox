// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package observability

import (
	"context"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.uber.org/zap"
)

// InstrumentSteps wraps every provision step so each run records its duration
// and result, and failures their error category. The steps' behavior and
// returned errors are unchanged. A nil Metrics returns the steps as they are.
func InstrumentSteps[T resource.Resource](m *Metrics, steps []provision.Step[T]) []provision.Step[T] {
	if m == nil {
		return steps
	}

	wrapped := make([]provision.Step[T], 0, len(steps))

	for _, step := range steps {
		name := step.Name()

		wrapped = append(wrapped, provision.NewStep(name, func(ctx context.Context, logger *zap.Logger, pctx provision.Context[T]) error {
			start := time.Now()
			err := step.Run(ctx, logger, pctx)
			result := StepResult(err)

			m.ProvisionStepDuration.WithLabelValues(name, result).Observe(time.Since(start).Seconds())

			if result == ResultError {
				m.ProvisionErrors.WithLabelValues(name, CategorizeError(err)).Inc()
			}

			return err
		}))
	}

	return wrapped
}
