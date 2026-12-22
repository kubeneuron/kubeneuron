// SPDX-License-Identifier: Apache-2.0

package types

import (
	"testing"
	"time"
)

func TestRemoveFirstNoticeSaysWhereTheNoticeStands(t *testing.T) {
	at := time.Date(2026, 12, 22, 5, 0, 0, 0, time.UTC)
	for state, want := range map[string]string{
		"":                       "",
		"unknown":                "",
		SuccessorNoticePending:   "remove-first hand-over, pending",
		SuccessorNoticeSent:      "remove-first hand-over, sent 2026-12-22T05:00:00Z",
		SuccessorNoticeSkipped:   "remove-first hand-over, not sent (no notification channel)",
		SuccessorNoticeDropped:   "remove-first hand-over, not sent (the operation was settled first)",
		RemoveFirstNoticeExpired: "remove-first hand-over, not sent (no notification channel accepted it in time)",
	} {
		if got := RemoveFirstNotice(&Incident{RemoveFirst: &RemoveFirstRecord{NoticeState: state, NoticeAt: &at}}); got != want {
			t.Errorf("%q: got %q, want %q", state, got, want)
		}
	}
	if got := RemoveFirstNotice(&Incident{}); got != "" {
		t.Errorf("without a record: %q", got)
	}
}

func TestRemoveFirstRecordCloneCopiesTheNoticeTime(t *testing.T) {
	at := time.Now()
	r := &RemoveFirstRecord{NoticeAt: &at}
	if c := r.Clone(); c.NoticeAt == r.NoticeAt || !c.NoticeAt.Equal(at) {
		t.Fatalf("clone %v of %v", c.NoticeAt, r.NoticeAt)
	}
}
