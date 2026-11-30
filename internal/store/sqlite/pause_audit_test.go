// SPDX-License-Identifier: Apache-2.0

package sqlite

import "github.com/kubeneuron/kubeneuron/internal/safety"

// The controller's gate finds the transactional write on the store it is
// given; the chain itself is checked in package sqlcore.
var _ safety.PauseAuditStore = (*Store)(nil)
