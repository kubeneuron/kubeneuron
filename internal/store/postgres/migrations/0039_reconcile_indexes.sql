-- SPDX-License-Identifier: Apache-2.0
-- Built before the controller serves. These indexes let the reconcile loop
-- check one pool, node, incident or job without reading unrelated history.

-- Limit every text key to 128 characters (512 bytes in UTF-8) or less,
-- including timestamps stored as text. Use substr(value, 1, 128) as a
-- filter. Compare and order by the full values in the query.
-- The provider is the scheme of the pinned provider ID, empty if it has
-- no :// separator. The plan's provider field need not be present.
CREATE INDEX idx_successor_notice_pending_pool ON incidents (
    substr(COALESCE((successor::json->>'pool'), ''), 1, 128),
    substr(COALESCE(left((cloud_identity::json->>'provider_id'),
          greatest(0, strpos((cloud_identity::json->>'provider_id'), '://') - 1)), ''), 1, 128)
) WHERE successor_notice_pending=1;
CREATE INDEX idx_successor_open_pool ON incidents (
    substr(COALESCE((successor::json->>'pool'), ''), 1, 128),
    substr(COALESCE(left((cloud_identity::json->>'provider_id'),
          greatest(0, strpos((cloud_identity::json->>'provider_id'), '://') - 1)), ''), 1, 128)
) WHERE successor_open=1;
CREATE INDEX idx_remove_first_open_pool ON incidents (
    substr(COALESCE((remove_first::json->>'pool'), ''), 1, 128),
    substr(COALESCE(left((cloud_identity::json->>'provider_id'),
          greatest(0, strpos((cloud_identity::json->>'provider_id'), '://') - 1)), ''), 1, 128)
) WHERE remove_first_open=1;
CREATE INDEX idx_remove_first_unsettled_pool ON incidents (
    substr(COALESCE((remove_first::json->>'pool'), ''), 1, 128),
    substr(COALESCE(left((cloud_identity::json->>'provider_id'),
          greatest(0, strpos((cloud_identity::json->>'provider_id'), '://') - 1)), ''), 1, 128)
) WHERE remove_first_unsettled=1;

-- A follower can be pinned to either the recorded machine or the target
-- of a remove-first delete. Instance and operation checks still apply.
CREATE INDEX idx_live_machine ON incidents (substr(node, 1, 128), (substr(cloud_identity::json->>'node_uid', 1, 128)))
    WHERE dry_run=0 AND cloud_identity<>'null';
CREATE INDEX idx_live_delete_target ON incidents (substr(node, 1, 128), (substr(remove_first::json->'delete_target'->>'node_uid', 1, 128)))
    WHERE dry_run=0 AND remove_first<>'null';

-- Keep open work separate from the time window on ended incidents.
CREATE INDEX idx_node_open ON incidents (substr(node, 1, 128), substr(state, 1, 128), substr(class, 1, 128))
    WHERE state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED');
-- Break ties on the full ID in the query. A long incident ID can
-- already fill an index entry on its own.
CREATE INDEX idx_open_interruptions ON incidents (substr(class, 1, 128), substr(opened_at, 1, 128) DESC)
    WHERE class='cloud-interruption'
      AND state IN ('OPEN','OBSERVING','EVALUATING','AWAITING_APPROVAL','EXECUTING','VERIFYING','NEEDS_HUMAN');
CREATE INDEX idx_node_ended ON incidents
    (substr(node, 1, 128), substr(COALESCE(NULLIF(resolved_at, ''), NULLIF(state_changed_at, ''), updated_at), 1, 128))
    WHERE state IN ('RESOLVED','EXPIRED','SUPERSEDED');

-- Page in creation order. Find timed-out runs still awaiting settlement
-- from the outstanding action IDs, using the run's primary key.
CREATE INDEX idx_autonomy_live ON operational_resources (substr(created_at, 1, 128), substr(id, 1, 128))
    WHERE kind='gpu-autonomy-plan' AND state NOT IN ('RolledBack','Expired');
CREATE INDEX idx_health_queued ON operational_resources (substr(created_at, 1, 128), substr(id, 1, 128))
    WHERE kind='health-check-run' AND state='queued';
CREATE INDEX idx_actions_outstanding ON actions (substr(id, 1, 128)) WHERE state IN ('pending','leased');

-- The controller's action names fit in the prefix. Do not index arbitrary
-- step names or results in full. Audit order is by id, not by the clock.
CREATE INDEX idx_audit_action ON audit_log (substr(incident_id, 1, 128), substr(action, 1, 128), id);
CREATE INDEX idx_audit_entered ON audit_log (substr(incident_id, 1, 128), substr(to_state, 1, 128), id)
    WHERE from_state<>to_state;
CREATE INDEX idx_audit_authorised ON audit_log (substr(incident_id, 1, 128), substr(actor, 1, 128), substr(time, 1, 128))
    WHERE to_state='EXECUTING' AND from_state<>'EXECUTING';
CREATE INDEX idx_audit_replacement ON audit_log (substr(incident_id, 1, 128), id)
    WHERE dry_run=0 AND result IN (
        'step-start: platform.replace_node', 'executing platform.replace_node',
        'step-outcome: executing platform.replace_node', 'step-outcome: unknown platform.replace_node'
    );

-- Pad UTC fractions to nine digits, including older whole-second receipts.
CREATE INDEX idx_job_checkpoint ON training_checkpoint_facts (
    substr(incident_id, 1, 128), substr(job_uid, 1, 128),
    (substr(received_at, 1, 19) || '.' || substr(rtrim(substr(received_at, 21), 'Z') || '000000000', 1, 9))
) WHERE kind='checkpoint';
