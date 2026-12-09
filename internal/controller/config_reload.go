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
	// notice is the notice of the failure, so each changed set of files
	// that fails is told of once.
	notice configNotice
	// pauseSetNotWritten is set when the last failed reload read the files
	// but could not write the node pause set to the store.
	pauseSetNotWritten bool
}

// noticePauses are the pauses between the sends of a config_not_loaded or
// successor_kept notice that no channel accepted, the last one repeated. A
// channel's queue holds such a notice twice if it is sent twice, unlike an
// approval round. So the first pause is longer than a delivery queue can hold
// one send (four tries of up to 10 s with their pauses, about a minute), and a
// send is not queued again while the one before it is still being tried,
// unless that one waited behind other items in its queue first.
var noticePauses = []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// configNotice is the config_not_loaded notice of one failure. It is sent
// until a notification channel accepts it, with noticePauses between
// the sends, and then not again for that failure. Only the log is no channel:
// with nothing else, its line is the notice. The state lives in memory, so
// after a restart or a change of leader the notice is sent again.
type configNotice struct {
	// failure is what the notice is about; "" while there is none.
	failure string
	// epoch changes with each failure, so a channel that accepts the notice
	// of an earlier one does not count for this one.
	epoch    int
	accepted bool
	sends    int
	next     time.Time
}

// due reports whether the notice of failure is to be sent at now and, if so,
// records the send: the epoch to report its delivery under, and how many
// sends of it came before. The caller holds the lock of the notice's owner.
func (n *configNotice) due(failure string, now time.Time) (send bool, epoch, before int) {
	if n.failure != failure {
		n.end()
		n.failure = failure
	}
	if n.accepted || now.Before(n.next) {
		return false, 0, 0
	}
	n.next = now.Add(jitter(noticePauses[min(n.sends, len(noticePauses)-1)]))
	n.sends++
	return true, n.epoch, n.sends - 1
}

// end forgets the notice: its failure is over.
func (n *configNotice) end() {
	*n = configNotice{epoch: n.epoch + 1}
}

// sendConfigNotice sends one send of a notice that due allowed; mu is the
// lock of the notice's owner.
func (c *Controller) sendConfigNotice(ctx context.Context, mu *sync.Mutex, n *configNotice, epoch, before int, message string) {
	accepted := func(string) {
		mu.Lock()
		defer mu.Unlock()
		if n.epoch == epoch {
			n.accepted = true
		}
	}
	if before == 1 {
		// Once per notice.
		c.log.Warn("config_not_loaded notice not accepted by a notification channel yet; sending it again until one does")
	}
	if len(notify.Channels(c.notifier)) == 0 {
		accepted("")
	}
	if c.notifier == nil {
		return
	}
	err := notify.NotifyReported(ctx, c.notifier, notify.NotifyEvent{Kind: notify.EventConfigNotLoaded, Message: message, Delivered: accepted})
	if err != nil {
		c.log.Error("configuration-not-loaded notification failed", "err", notify.RedactError(err))
	}
}

// ConfigReloadFailed records a reload of the configuration files that
// failed; failure identifies what failed (the digest of the files, or that
// they could not be read), and pauseSetNotWritten that the files were read
// but the node pause set could not be written to the store. Steps are held
// until a reload succeeds. Once the failure is confirmed, the leader sends
// its notice until a channel accepts it.
func (c *Controller) ConfigReloadFailed(ctx context.Context, failure string, pauseSetNotWritten bool, now time.Time, leader bool) {
	r := &c.configReload
	r.mu.Lock()
	if r.failures == 0 {
		r.since = now
	}
	r.failures++
	r.pauseSetNotWritten = pauseSetNotWritten
	var send bool
	var epoch, before int
	if leader && r.failures >= configReloadConfirmAfter {
		send, epoch, before = r.notice.due(failure, now)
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
	c.sendConfigNotice(ctx, &r.mu, &r.notice, epoch, before, fmt.Sprintf(message, since.UTC().Format(time.RFC3339)))
}

// ConfigReloaded records that the configuration in force is the one in the
// files: a reload succeeded, or the files are back to the loaded ones.
func (c *Controller) ConfigReloaded() {
	r := &c.configReload
	r.mu.Lock()
	r.failures, r.since, r.pauseSetNotWritten = 0, time.Time{}, false
	r.notice.end()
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

// ConfigReloadPauseSetWriteFailing is true while the last try of the reload
// read the files but could not write the node pause set to the store,
// confirmed or not.
func (c *Controller) ConfigReloadPauseSetWriteFailing() bool {
	failing, _, _, pauseSet := c.configReloadState()
	return failing && pauseSet
}

func (c *Controller) configReloadState() (failing, confirmed bool, since time.Time, pauseSetNotWritten bool) {
	r := &c.configReload
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failures > 0, r.failures >= configReloadConfirmAfter, r.since, r.pauseSetNotWritten
}

// pauseSetWrite is the state of the leader's last writes of the node pause
// set to the store with leader election. The leader writes the set apart from
// the reload of the files, so a failed write does not fail that reload.
type pauseSetWrite struct {
	mu       sync.Mutex
	failures int
	since    time.Time
	notice   configNotice
}

// PauseSetWriteFailed records that the leader failed to write the node pause
// set to the store while it was not reloading the files. Steps are not held:
// a pause added in the files is in force, and a pause removed from them still
// holds its node until the write succeeds. From the second failed try in a
// row, while the files load, its notice is sent until a channel accepts it.
func (c *Controller) PauseSetWriteFailed(ctx context.Context, now time.Time) {
	w := &c.pauseSetWrite
	w.mu.Lock()
	if w.failures == 0 {
		w.since = now
	}
	w.failures++
	failures, since := w.failures, w.since
	w.mu.Unlock()
	if failures < configReloadConfirmAfter {
		return
	}
	if failing, _, _, _ := c.configReloadState(); failing {
		return
	}
	w.mu.Lock()
	send, epoch, before := w.notice.due(pauseSetWriteFailure, now)
	w.mu.Unlock()
	if !send {
		return
	}
	c.sendConfigNotice(ctx, &w.mu, &w.notice, epoch, before, fmt.Sprintf(notify.PauseSetNotWrittenFilesLoadedMessage, since.UTC().Format(time.RFC3339)))
}

// pauseSetWriteFailure is what the notice of a failed write of the node
// pause set is about: one failure until a good write.
const pauseSetWriteFailure = "pause set not written"

// PauseSetWriteEnded clears that state: the write succeeded, or this process
// is no longer the leader and so no longer writes the set.
func (c *Controller) PauseSetWriteEnded() {
	w := &c.pauseSetWrite
	w.mu.Lock()
	w.failures, w.since = 0, time.Time{}
	w.notice.end()
	w.mu.Unlock()
}

// PauseSetNotWrittenSince is the first failed try to write the node pause set
// since the last good write, once two tries in a row failed; ok is false
// otherwise, and while the reload of the files fails, which is reported on its
// own.
func (c *Controller) PauseSetNotWrittenSince() (since time.Time, ok bool) {
	if failing, _, _, _ := c.configReloadState(); failing {
		return time.Time{}, false
	}
	w := &c.pauseSetWrite
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.since, w.failures >= configReloadConfirmAfter
}
