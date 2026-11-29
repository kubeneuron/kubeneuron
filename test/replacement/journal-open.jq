# SPDX-License-Identifier: Apache-2.0
# Read with jq -Rn: passes when the agent log on stdin says the agent opened
# the journal that inject-xid.sh writes to, the node's /run/log/journal,
# which the journal-run agent mounts at /host/run/log/journal.
[inputs | fromjson? | objects | select(.msg == "journal kernel log source open" and .dir == "/host/run/log/journal")] | length > 0
