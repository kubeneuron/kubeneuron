// SPDX-License-Identifier: Apache-2.0

package notify

import "context"

// What a channel's queue admits depends on what waits in it already. Its one
// worker delivers in order, so during an outage the queue fills with whatever
// is offered most: stored notices, which are offered again until a channel
// accepts one. They are admitted only to the first quarter of the queue, and
// lose nothing by waiting in the store. Events without a stored copy leave the
// last quarter to approval requests.
const (
	asyncNoticeLimit = asyncQueueSize / 4
	asyncEventLimit  = asyncQueueSize - asyncQueueSize/4
)

// limit is the queue length at which item is not admitted any more.
func (item asyncItem) limit() int {
	switch {
	case item.incident != nil:
		return asyncQueueSize
	case item.key != "":
		return asyncNoticeLimit
	}
	return asyncEventLimit
}

// room reports whether an item with limit would be admitted now. A stopped
// queue admits nothing and is not full either.
func (a *Async) room(limit int) (room, stopped bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.stopped && len(a.queue) < limit, a.stopped
}

// queues lists the channels of n that have a queue, and counts the others.
func queues(n Notifier) (async []*Async, direct int) {
	switch n := n.(type) {
	case nil, *Log:
	case *Async:
		async = append(async, n)
	case Multi:
		for _, member := range n {
			more, others := queues(member)
			async, direct = append(async, more...), direct+others
		}
	default:
		direct++
	}
	return async, direct
}

// NoticeRoom reports whether a channel of n can take a stored notice now, so
// a caller need not prepare one that would only stay in the store. It is true
// for a notifier without a queue.
func NoticeRoom(n Notifier) bool {
	async, direct := queues(n)
	for _, a := range async {
		if room, _ := a.room(asyncNoticeLimit); room {
			return true
		}
	}
	return direct > 0 || len(async) == 0
}

// ApprovalQueuesFull names the channels of n whose queue cannot take an
// approval request now.
func ApprovalQueuesFull(n Notifier) map[string]bool {
	full := map[string]bool{}
	async, _ := queues(n)
	for _, a := range async {
		if room, stopped := a.room(asyncQueueSize); !room && !stopped {
			full[a.ChannelName()] = true
		}
	}
	return full
}

// noticeOffer collects, during one offer, what became of it. It is used only on
// the caller's goroutine.
type noticeOffer struct {
	taken  bool
	logged bool
	full   []*Async
}

// OfferNotice sends ev, a notice with a stored copy, through n. It reports
// whether a channel took it or holds it already; when none did, the copy in
// the store is all there is and nothing is lost. A channel without room loses
// the notice only when another one took it, since the first to accept it ends
// the stored copy, and is counted then.
func OfferNotice(ctx context.Context, n Notifier, ev NotifyEvent) (bool, error) {
	offer := &noticeOffer{}
	ev.offer = offer
	err := NotifyReported(ctx, n, ev)
	if offer.taken {
		for _, a := range offer.full {
			a.eventLost(ev)
		}
	}
	return offer.taken, err
}

// OfferEvent sends ev, which has no stored copy, through n. It reports whether
// a channel took it: queued it, or was called when it has no queue. Each
// channel without room counts it as lost, as for a plain Notify. The log
// counts as taking it only when it is the sole destination.
func OfferEvent(ctx context.Context, n Notifier, ev NotifyEvent) (bool, error) {
	if n == nil {
		return false, nil
	}
	offer := &noticeOffer{}
	ev.offer = offer
	err := NotifyReported(ctx, n, ev)
	for _, a := range offer.full {
		a.eventLost(ev)
	}
	return offer.taken || (offer.logged && len(Channels(n)) == 0), err
}
