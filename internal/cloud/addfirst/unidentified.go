// SPDX-License-Identifier: Apache-2.0

package addfirst

import "errors"

// ErrSuccessorUnidentified means that the group is back at its planned
// size but no saved name lets us check for a machine outside the group.
var ErrSuccessorUnidentified = errors.New("the replacement machine could not be identified")
