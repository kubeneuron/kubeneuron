// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

const stateSnapshot = "aks_members"

// Save the original set before the first write. Never reconstruct it from
// the count or tag of a pool that might already have changed.
type membership struct {
	Original    []machine
	New         machine
	Autoscaling bool
}

func (m membership) encode() string {
	b, _ := json.Marshal(m) // contains only strings, slices and a bool
	return string(b)
}

func membershipOf(data string) membership {
	var m membership
	if json.Unmarshal([]byte(data), &m) != nil {
		return membership{}
	}
	return m
}

// Bind a new machine only at the transition from growing to deleting.
// The gate checks that this is the sole addition and all originals remain.
func (m membership) withAddition(live []machine) membership {
	if m.New != (machine{}) || m.Autoscaling {
		return m
	}
	known := map[string]bool{}
	for _, x := range m.Original {
		known[strings.ToLower(x.Name)] = true
	}
	for _, x := range live {
		if !known[strings.ToLower(x.Name)] {
			m.New = x
			break
		}
	}
	return m
}

type writePlan struct {
	membership
	old    machine
	before int32
	token  string // nonempty only on add-first
	marker string
}

func addPlan(s cloud.Successor) writePlan {
	n, names, err := plannedPool(s)
	m := membershipOf(s.State[stateSnapshot])
	if err != nil || s.Operation == "" || !sameMembers(names, machineNames(m.Original)) {
		return writePlan{}
	}
	m.New = machine{s.State[stateSuccessorMachine], strings.TrimPrefix(s.ProviderID, "azure://")}
	token := poolmarker.SuccessorToken(s.Operation)
	return writePlan{m, machine{s.State[stateMachine], s.Instance}, n, token, marker(token, n)}
}

func removePlan(g removefirst.Grow, id string) writePlan {
	return writePlan{membershipOf(g.Snapshot), machine{g.Machine, id}, g.Before, "", g.Marker}
}

type poolStep int

const (
	growPool poolStep = iota
	deleteOriginal
	deleteSuccessor
	finishReplacement
	finishRelease
	// Read-only verification of a previously cleared operation.
	observedReplacement
	observedRelease
)

var errPoolBusy = errors.New("azure: agent pool is busy; retry")

// checkWrite is the common decision for both orders. Only nil permits
// the requested step. A changing pool can be read again. Any unrecognised
// settled state needs a person. The list and pool GET are separate reads.
func (p writePlan) checkWrite(step poolStep, pl pool, live []machine) error {
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		if strings.EqualFold(pl.ProvisioningState, "Updating") && (step != observedReplacement || p.token != "") {
			return errPoolBusy
		}
		return cloud.ErrNeedsOperator
	}
	if p.before <= 0 || int(p.before) != len(p.Original) || int(pl.Count) != len(live) || pl.Autoscaling != p.Autoscaling {
		return cloud.ErrNeedsOperator
	}
	add := p.token != ""
	if p.Autoscaling && (add || (step != deleteOriginal && step != observedReplacement)) {
		return cloud.ErrNeedsOperator
	}
	if pl.deallocates() && (step == growPool || step == deleteOriginal || step == deleteSuccessor) {
		return cloud.ErrNeedsOperator
	}
	key, owner := replacingTag, p.old.Name
	if add {
		key, owner = successorTag, p.token
	}
	if owner == "" || strings.Contains(owner, ":") || (!p.Autoscaling && p.marker != marker(owner, p.before)) || (p.Autoscaling && p.marker != "") {
		return cloud.ErrNeedsOperator
	}
	// The grow creates the tag. An autoscaler-owned delete has no grow.
	tagged := step != growPool && !p.Autoscaling && step != observedRelease && step != observedReplacement
	for k := range pl.Tags {
		if (strings.EqualFold(k, replacingTag) || strings.EqualFold(k, successorTag)) && (!tagged || k != key) {
			return cloud.ErrNeedsOperator
		}
	}
	if tagged && pl.Tags[key] != p.marker {
		return cloud.ErrNeedsOperator
	}

	want := make(map[string]string, len(p.Original)+1)
	paths := make(map[string]bool, len(p.Original)+1)
	insert := func(m machine) bool {
		name, id := strings.ToLower(m.Name), strings.ToLower(m.ResourceID)
		if name == "" || id == "" || want[name] != "" || paths[id] {
			return false
		}
		want[name] = id
		paths[id] = true
		return true
	}
	for _, m := range p.Original {
		if !insert(m) {
			return cloud.ErrNeedsOperator
		}
	}
	old := strings.ToLower(p.old.Name)
	if want[old] == "" || !strings.EqualFold(want[old], p.old.ResourceID) {
		return cloud.ErrNeedsOperator
	}
	switch step {
	case growPool:
		if p.New != (machine{}) {
			return cloud.ErrNeedsOperator
		}
	case finishRelease, observedRelease:
		if !add {
			return cloud.ErrNeedsOperator
		}
		if p.New != (machine{}) {
			if !insert(p.New) {
				return cloud.ErrNeedsOperator
			}
			delete(want, strings.ToLower(p.New.Name))
		}
	case deleteOriginal, deleteSuccessor, finishReplacement, observedReplacement:
		if step == deleteSuccessor && !add {
			return cloud.ErrNeedsOperator
		}
		if p.Autoscaling {
			if p.New != (machine{}) {
				return cloud.ErrNeedsOperator
			}
		} else if !insert(p.New) {
			return cloud.ErrNeedsOperator
		}
		if step == finishReplacement || step == observedReplacement {
			delete(want, old)
		}
	default:
		return cloud.ErrNeedsOperator
	}
	if len(want) != len(live) {
		return cloud.ErrNeedsOperator
	}
	for _, m := range live {
		name := strings.ToLower(m.Name)
		if want[name] == "" || !strings.EqualFold(want[name], m.ResourceID) {
			return cloud.ErrNeedsOperator
		}
		delete(want, name)
	}
	return nil
}

func targetError(err error) error {
	if errors.Is(err, cloud.ErrNeedsOperator) {
		return errors.Join(err, removefirst.ErrTargetChanged)
	}
	return err
}
