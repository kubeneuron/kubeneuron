-- SPDX-License-Identifier: Apache-2.0
-- Incident notices that no notification channel has accepted yet. A notice
-- is written in the transaction that records what it reports and deleted
-- when a channel accepts it, so every row here still waits. dedup_key keeps
-- a repeated write from queueing the same notice twice. A new table: a
-- controller of an earlier release does not read it.
CREATE TABLE IF NOT EXISTS pending_notices (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    kind        TEXT NOT NULL,
    incident_id TEXT NOT NULL,
    node        TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL DEFAULT '',
    dedup_key   TEXT NOT NULL,
    message     TEXT NOT NULL,
    created_at  TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_pending_notices_dedup ON pending_notices (dedup_key);
CREATE INDEX IF NOT EXISTS idx_pending_notices_incident ON pending_notices (incident_id, id);
