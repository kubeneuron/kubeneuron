-- SPDX-License-Identifier: Apache-2.0
-- Whether the notice of a successor that an ended operation left running
-- waits for a notification channel, so the sweep that sends it and the
-- retention pass that keeps its incident need not decode every row. A
-- constant default adds the column without rewriting the rows.
ALTER TABLE incidents ADD COLUMN successor_notice_pending INTEGER NOT NULL DEFAULT 0;
