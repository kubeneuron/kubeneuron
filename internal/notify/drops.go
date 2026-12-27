// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"sync"
	"time"
)

// Drops counts the notifications the asynchronous channels lost since the
// controller started, for kubeneuronctl status and the panel: dropped because
// a channel's queue had no room for it, or dead-lettered after the last delivery attempt
// failed. It keeps counts, times and channel names, nothing a notification
// said. The channels of one controller share it; a nil *Drops counts nothing.
type Drops struct {
	mu         sync.Mutex
	now        func() time.Time
	since      time.Time
	queueFull  DropCount
	deadLetter DropCount
}

// DropCount is one cause of loss: how many notifications, how many of them
// approval requests, and when and on which channel the last one was lost.
type DropCount struct {
	Count            int
	ApprovalRequests int
	Last             time.Time
	LastChannel      string
}

// DropSummary is what Drops counted since Since.
type DropSummary struct {
	Since      time.Time
	QueueFull  DropCount
	DeadLetter DropCount
}

// NewDrops starts counting now.
func NewDrops() *Drops {
	return &Drops{now: time.Now, since: time.Now()}
}

// Summary returns the counts so far.
func (d *Drops) Summary() DropSummary {
	d.mu.Lock()
	defer d.mu.Unlock()
	return DropSummary{Since: d.since, QueueFull: d.queueFull, DeadLetter: d.deadLetter}
}

// queueFullOn counts a notification dropped because channel's queue had no room for it.
func (d *Drops) queueFullOn(channel string, approval bool) {
	if d != nil {
		d.add(&d.queueFull, channel, approval)
	}
}

// deadLetterOn counts a notification dead-lettered on channel.
func (d *Drops) deadLetterOn(channel string, approval bool) {
	if d != nil {
		d.add(&d.deadLetter, channel, approval)
	}
}

func (d *Drops) add(count *DropCount, channel string, approval bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	count.Count++
	if approval {
		count.ApprovalRequests++
	}
	count.Last = d.now()
	count.LastChannel = channel
}
