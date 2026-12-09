-- SPDX-License-Identifier: Apache-2.0
-- Whether the incident's remove-first replacement was left for an operator
-- and is not settled yet, for a record that names its pool. While it is, no
-- new remove-first replacement is planned on that pool and the retention pass
-- keeps the incident, without
-- decoding every row. Only the incidents that have such a record are
-- rewritten.
ALTER TABLE incidents ADD COLUMN remove_first_unsettled INTEGER NOT NULL DEFAULT 0;
UPDATE incidents SET remove_first_unsettled=1 WHERE (remove_first::jsonb)->>'outcome'='needs-operator' AND COALESCE((remove_first::jsonb)->>'pool','')<>'';
