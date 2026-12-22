-- SPDX-License-Identifier: Apache-2.0
-- Save the GPU count used by reports for node-wide incidents without an
-- opening inventory. Registrations already marked deleted keep their age.
ALTER TABLE incidents ADD COLUMN deleted_node_gpus INTEGER;
UPDATE incidents SET deleted_node_gpus=COALESCE(jsonb_array_length(NULLIF(nodes.gpus,'null')::jsonb),0)
FROM nodes WHERE nodes.name=incidents.node AND nodes.deleted_at IS NOT NULL
  AND incidents.repair_node_uid IN ('',nodes.node_uid)
  AND COALESCE((incidents.cloud_identity::jsonb)->>'node_uid','') IN ('',nodes.node_uid)
  AND incidents.accelerators IN ('null','[]','')
  AND incidents.gpu_uuid='' AND incidents.pci_addr='';
