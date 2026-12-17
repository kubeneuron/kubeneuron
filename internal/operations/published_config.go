// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"sync"

	"github.com/kubeneuron/kubeneuron/internal/decision"
)

// PublishedConfigReader reports whether the controller has not yet loaded the
// configuration the operator published. An error is a published
// configuration that could not be read or compared.
type PublishedConfigReader func(context.Context) (bool, error)

type publishedConfigMemoKey struct{}

// publishedConfigMemo makes the decisions of one fleet page, or of one
// autonomy admission or bake pass, read the published configuration once,
// however many nodes a window holds.
type publishedConfigMemo struct {
	once      sync.Once
	notLoaded bool
	err       error
}

func withPublishedConfigMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, publishedConfigMemoKey{}, &publishedConfigMemo{})
}

// notePublishedConfig captures, for a request a maintenance window holds,
// whether the controller has not yet loaded the configuration the operator
// published: the window was read from the loaded one. It reads the published
// configuration only for such a request. When the read fails, the snapshot
// keeps the window's own reason and the error goes to the log.
func (m *Manager) notePublishedConfig(ctx context.Context, snapshot *decision.Snapshot) {
	if m.publishedConfigNotLoaded == nil || !decision.MaintenanceWindowHolds(*snapshot) {
		return
	}
	var notLoaded bool
	var err error
	if memo, ok := ctx.Value(publishedConfigMemoKey{}).(*publishedConfigMemo); ok {
		memo.once.Do(func() { memo.notLoaded, memo.err = m.publishedConfigNotLoaded(ctx) })
		notLoaded, err = memo.notLoaded, memo.err
	} else {
		notLoaded, err = m.publishedConfigNotLoaded(ctx)
	}
	if err != nil {
		m.log.Warn("cannot compare the published configuration with the loaded one; deciding on the loaded one",
			"node", snapshot.Node.Name, "err", err)
		return
	}
	snapshot.PublishedConfigNotLoaded = notLoaded
}
