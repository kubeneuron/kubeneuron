// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
)

// configFilesNotLoadedReason holds a step while the configuration files
// changed and could not be loaded: the controller still runs the earlier
// configuration, which may lack a maintenance window, a pause or a mode the
// files now declare.
const configFilesNotLoadedReason = "the controller has failed to load its configuration files and still runs the configuration it loaded before; the step is retried when the files load. To check, find `runtime configuration reload failed` in the controller log and correct what it reports"

// pauseSetNotWrittenReason holds a step while the configuration files were
// read but, at the last try, the node pause set could not be written to the
// store, so the files are not in force.
const pauseSetNotWrittenReason = "the controller read its configuration files but, at the last try, could not write the node pause set to its store, and still runs the configuration it loaded before; the step is retried when the write succeeds. To check, find `runtime configuration reload failed` in the controller log and check that the store can be reached"

// configReloadConfirmAfter is how many failed reloads in a row make the
// failure one a person is told of. One failed read can be the kubelet
// swapping the mounted files; the step is held from the first failure all
// the same, only without an audit row, a status line or a notice.
const configReloadConfirmAfter = 2

// configReload is the state of the last reloads of the configuration files.
type configReload struct {
	mu       sync.Mutex
	failures int
	since    time.Time
	// notified is the failure whose notice was sent, so each changed set of
	// files that fails is told of once.
	notified string
	// pauseSetNotWritten is set when the last failed reload read the files
	// but could not write the node pause set to the store.
	pauseSetNotWritten bool
}

// ConfigReloadFailed records a reload of the configuration files that
// failed; failure identifies what failed (the digest of the files, or that
// they could not be read), and pauseSetNotWritten that the files were read
// but the node pause set could not be written to the store. Steps are held
// until a reload succeeds. Once the failure is confirmed, the leader sends
// one notice per failure.
func (c *Controller) ConfigReloadFailed(ctx context.Context, failure string, pauseSetNotWritten bool, now time.Time, leader bool) {
	r := &c.configReload
	r.mu.Lock()
	if r.failures == 0 {
		r.since = now
	}
	r.failures++
	r.pauseSetNotWritten = pauseSetNotWritten
	send := leader && r.failures >= configReloadConfirmAfter && r.notified != failure
	if send {
		r.notified = failure
	}
	since := r.since
	r.mu.Unlock()
	if !send {
		return
	}
	message := notify.ConfigNotLoadedMessage
	if pauseSetNotWritten {
		message = notify.PauseSetNotWrittenMessage
	}
	if err := c.notify(ctx, notify.NotifyEvent{Kind: notify.EventConfigNotLoaded, Message: fmt.Sprintf(message, since.UTC().Format(time.RFC3339))}); err != nil {
		c.log.Error("configuration-not-loaded notification failed", "err", err)
	}
}

// ConfigReloaded records that the configuration in force is the one in the
// files: a reload succeeded, or the files are back to the loaded ones.
func (c *Controller) ConfigReloaded() {
	r := &c.configReload
	r.mu.Lock()
	r.failures, r.since, r.notified, r.pauseSetNotWritten = 0, time.Time{}, "", false
	r.mu.Unlock()
}

// ConfigReloadFailedAt is when the configuration files first failed to
// load, once the failure is confirmed; ok is false otherwise.
func (c *Controller) ConfigReloadFailedAt() (since time.Time, ok bool) {
	failing, confirmed, since, _ := c.configReloadState()
	return since, failing && confirmed
}

// ConfigReloadPauseSetNotWritten is true while a confirmed failure of the
// reload is, at the last try, a failed write of the node pause set to the
// store, not a failure to load the files.
func (c *Controller) ConfigReloadPauseSetNotWritten() bool {
	failing, confirmed, _, pauseSet := c.configReloadState()
	return failing && confirmed && pauseSet
}

func (c *Controller) configReloadState() (failing, confirmed bool, since time.Time, pauseSetNotWritten bool) {
	r := &c.configReload
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failures > 0, r.failures >= configReloadConfirmAfter, r.since, r.pauseSetNotWritten
}
