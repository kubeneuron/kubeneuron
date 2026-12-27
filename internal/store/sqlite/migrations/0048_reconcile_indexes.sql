-- SPDX-License-Identifier: Apache-2.0
-- Built before the controller serves. These indexes let the reconcile loop
-- check one pool, node, incident or job without reading unrelated history.

-- The provider is the scheme of the pinned provider ID, empty if it has
-- no :// separator. The plan's provider field need not be present.
CREATE INDEX idx_successor_notice_pending_pool ON incidents (
    (COALESCE(json_extract(successor, '$.pool'), '')),
    (COALESCE(substr(json_extract(cloud_identity, '$.provider_id'), 1,
          max(0, instr(json_extract(cloud_identity, '$.provider_id'), '://') - 1)), ''))
) WHERE successor_notice_pending=1;
CREATE INDEX idx_successor_open_pool ON incidents (
    (COALESCE(json_extract(successor, '$.pool'), '')),
    (COALESCE(substr(json_extract(cloud_identity, '$.provider_id'), 1,
          max(0, instr(json_extract(cloud_identity, '$.provider_id'), '://') - 1)), ''))
) WHERE successor_open=1;
CREATE INDEX idx_remove_first_open_pool ON incidents (
    (COALESCE(json_extract(remove_first, '$.pool'), '')),
    (COALESCE(substr(json_extract(cloud_identity, '$.provider_id'), 1,
          max(0, instr(json_extract(cloud_identity, '$.provider_id'), '://') - 1)), ''))
) WHERE remove_first_open=1;
CREATE INDEX idx_remove_first_unsettled_pool ON incidents (
    (COALESCE(json_extract(remove_first, '$.pool'), '')),
    (COALESCE(substr(json_extract(cloud_identity, '$.provider_id'), 1,
          max(0, instr(json_extract(cloud_identity, '$.provider_id'), '://') - 1)), ''))
) WHERE remove_first_unsettled=1;

-- A follower can be pinned to either the recorded machine or the target
-- of a remove-first delete. Instance and operation checks still apply.
CREATE INDEX idx_live_machine ON incidents (node, (json_extract(cloud_identity, '$.node_uid')))
    WHERE dry_run=0 AND cloud_identity<>'null';
CREATE INDEX idx_live_delete_target ON incidents (node, (json_extract(remove_first, '$.delete_target.node_uid')))
    WHERE dry_run=0 AND remove_first<>'null';

-- Keep open work separate from the time window on ended incidents.
CREATE INDEX idx_node_open ON incidents (node, state, class)
    WHERE state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED');
CREATE INDEX idx_open_interruptions ON incidents (class, opened_at DESC, id)
    WHERE class='cloud-interruption'
      AND state IN ('OPEN','OBSERVING','EVALUATING','AWAITING_APPROVAL','EXECUTING','VERIFYING','NEEDS_HUMAN');
CREATE INDEX idx_node_ended ON incidents
    (node, (COALESCE(NULLIF(resolved_at, ''), NULLIF(state_changed_at, ''), updated_at)))
    WHERE state IN ('RESOLVED','EXPIRED','SUPERSEDED');

-- Page in creation order. Find timed-out runs still awaiting settlement
-- from the outstanding action IDs, using the run's primary key.
CREATE INDEX idx_autonomy_live ON operational_resources (created_at, id)
    WHERE kind='gpu-autonomy-plan' AND state NOT IN ('RolledBack','Expired');
CREATE INDEX idx_health_queued ON operational_resources (created_at, id)
    WHERE kind='health-check-run' AND state='queued';
CREATE INDEX idx_actions_outstanding ON actions (id) WHERE state IN ('pending','leased');

-- The controller's action names fit in the prefix. Do not index arbitrary
-- step names or results in full. Audit order is by id, not by the clock.
CREATE INDEX idx_audit_action ON audit_log (incident_id, substr(action, 1, 64), id);
CREATE INDEX idx_audit_entered ON audit_log (incident_id, to_state, id)
    WHERE from_state<>to_state;
CREATE INDEX idx_audit_authorised ON audit_log (incident_id, substr(actor, 1, 128), time)
    WHERE to_state='EXECUTING' AND from_state<>'EXECUTING';
CREATE INDEX idx_audit_replacement ON audit_log (incident_id, id)
    WHERE dry_run=0 AND result IN (
        'step-start: platform.replace_node', 'executing platform.replace_node',
        'step-outcome: executing platform.replace_node', 'step-outcome: unknown platform.replace_node'
    );

-- Pad UTC fractions to nine digits, including older whole-second receipts.
CREATE INDEX idx_job_checkpoint ON training_checkpoint_facts (
    incident_id, job_uid,
    (substr(received_at, 1, 19) || '.' || substr(rtrim(substr(received_at, 21), 'Z') || '000000000', 1, 9))
) WHERE kind='checkpoint';
