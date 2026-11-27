-- SPDX-License-Identifier: Apache-2.0
-- Whether the incident's successor was left running for an operator and is
-- not settled yet, so the list of kept machines and the retention pass that
-- keeps their incidents need not decode every row. Only the incidents that
-- have such a successor are rewritten.
ALTER TABLE incidents ADD COLUMN successor_kept INTEGER NOT NULL DEFAULT 0;
UPDATE incidents SET successor_kept=1 WHERE json_extract(successor, '$.outcome')='needs-operator';
