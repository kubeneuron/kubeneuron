// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type trainingWorkerSource interface {
	TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error)
}

type trainingWorkerStore interface {
	SaveTrainingWorkers(context.Context, string, []types.TrainingWorker) error
	TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error)
}

// captureTrainingWorkers records the allocation before the first recovery step.
// Discovery failure leaves the observation unknown. Kubernetes errors may
// contain workload names, so keep their detail at debug level.
func (c *Controller) captureTrainingWorkers(ctx context.Context, inc *types.Incident) error {
	source, ok := c.platform.(trainingWorkerSource)
	if !ok {
		return nil
	}
	target, ok := c.store.(trainingWorkerStore)
	if !ok {
		return nil
	}
	// The store keeps the first observation only, an empty one included: an
	// incident that stays OPEN over several passes is not looked up again. An
	// observation that cannot be read does not hold the incident.
	if saved, err := target.TrainingWorkers(ctx, inc.ID); err == nil && saved != nil {
		return nil
	}
	// A listing that could not be saved is saved by the next tries: it is the
	// earlier of the two.
	key := retryKey{inc.ID, retryWorkers}
	if unsaved, ok := c.turns.unsaved(key, inc.Target.Node); ok {
		return target.SaveTrainingWorkers(ctx, inc.ID, unsaved.([]types.TrainingWorker))
	}
	try, done := c.turns.repeat(key)
	if !try {
		return nil
	}
	at := c.turns.time()
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	workers, err := source.TrainingWorkers(lookup, inc.Target.Node)
	done(err)
	if err != nil {
		c.log.Debug("training worker discovery unavailable", "incident", inc.ID, "err", err)
		return nil
	}
	if err := target.SaveTrainingWorkers(ctx, inc.ID, workers); err != nil {
		c.turns.keepUnsaved(key, inc.Target.Node, at, workers)
		return err
	}
	return nil
}

// IncidentTrainingWorkers reads the original allocation even after the pods disappear.
func (c *Controller) IncidentTrainingWorkers(ctx context.Context, id string) ([]types.TrainingWorker, error) {
	reader, ok := c.store.(interface {
		TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error)
	})
	if !ok {
		return nil, nil
	}
	return reader.TrainingWorkers(ctx, id)
}
