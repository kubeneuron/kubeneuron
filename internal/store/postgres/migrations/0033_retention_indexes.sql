-- SPDX-License-Identifier: Apache-2.0
-- The retention pass deletes in batches. Each batch takes the oldest rows by
-- the column that ages them, the events with their id as well so that the
-- pass walks them in order, and what refers to an incident by its incident.
-- The partial indexes list the states exactly as the pass does.
-- CREATE INDEX blocks writes to its table until it is built. Nothing writes
-- then: the controller migrates before it serves, the Recreate strategy stops
-- the old one first, and the migration lock holds a second start. CONCURRENTLY
-- cannot run in the transaction a migration runs in.
CREATE INDEX idx_events_timestamp ON events (timestamp, id);
CREATE INDEX idx_event_outbox_finished ON event_outbox (state, updated_at) WHERE state IN ('done','dead');
CREATE INDEX idx_actions_finished ON actions (state, updated_at) WHERE state IN ('done','dead','cancelled');
CREATE INDEX idx_actions_incident ON actions (incident_id);
CREATE INDEX idx_incidents_ended ON incidents (state, updated_at) WHERE state IN ('RESOLVED','EXPIRED','SUPERSEDED');
CREATE INDEX idx_approvals_incident ON approvals (incident_id);
