// SPDX-License-Identifier: Apache-2.0

package simaws

import (
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	ct "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// Timing is how long the group takes to act on a termination, as EKS shows
// it. A terminated member stays in the group as Terminating, then
// Terminating:Wait and Terminating:Proceed, and leaves after Leave; EC2
// reports it shutting-down until then. The desired capacity changes at once.
// Without a decrement, the member that replaces it appears after Launch as
// Pending and is InService half a Launch later. Zero values change the
// membership at once.
type Timing struct {
	Leave  time.Duration
	Launch time.Duration
}

// DefaultTiming keeps each state visible to the controller's reads while
// adding well under a minute to a rehearsal. On EKS the old member left after
// several minutes and the replacing one joined after about a minute.
var DefaultTiming = Timing{Leave: 45 * time.Second, Launch: 15 * time.Second}

// TimingFromEnv reads REHEARSAL_AWS_LEAVE and REHEARSAL_AWS_LAUNCH as Go
// durations over DefaultTiming.
func TimingFromEnv() (Timing, error) {
	t := DefaultTiming
	for name, d := range map[string]*time.Duration{"REHEARSAL_AWS_LEAVE": &t.Leave, "REHEARSAL_AWS_LAUNCH": &t.Launch} {
		value := os.Getenv(name)
		if value == "" {
			continue
		}
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 {
			return Timing{}, fmt.Errorf("%s: want a non-negative duration, got %q", name, value)
		}
		*d = parsed
	}
	return t, nil
}

// timeline holds the changes a termination still has to make. It is saved
// with the restart snapshot, so a restarted controller sees the group carry
// on from where it was.
type timeline struct {
	Leaving   map[string]time.Time `json:"leaving,omitempty"`
	Launching map[string]launch    `json:"launching,omitempty"`
}

type launch struct {
	At   time.Time `json:"at"`
	Zone string    `json:"zone"`
}

func (s *Scaling) member(id string) int {
	return slices.IndexFunc(s.group.Instances, func(i at.Instance) bool { return aws.ToString(i.InstanceId) == id })
}

// leave starts the termination of member id. The caller holds s.mu and s.ec.mu.
func (s *Scaling) leave(id string, now time.Time) {
	if s.timeline.Leaving == nil {
		s.timeline.Leaving = map[string]time.Time{}
	}
	s.timeline.Leaving[id] = now
	s.ec.States[id] = ct.InstanceStateNameShuttingDown
	s.advance(now)
}

// replace schedules the member that the group launches in place of a member
// terminated without a decrement. The caller holds s.mu and s.ec.mu.
func (s *Scaling) replace(id, zone string, now time.Time) {
	if s.timeline.Launching == nil {
		s.timeline.Launching = map[string]launch{}
	}
	s.timeline.Launching[id] = launch{At: now, Zone: zone}
	s.advance(now)
}

// advance applies what the timeline has reached by now. The caller holds
// s.mu and s.ec.mu.
func (s *Scaling) advance(now time.Time) {
	for id, started := range s.timeline.Leaving {
		elapsed := now.Sub(started)
		i := s.member(id)
		if elapsed >= s.timing.Leave {
			if i >= 0 {
				s.group.Instances = slices.Delete(s.group.Instances, i, i+1)
			}
			s.ec.States[id] = ct.InstanceStateNameTerminated
			s.finish("terminate-"+id, started.Add(s.timing.Leave))
			delete(s.timeline.Leaving, id)
			continue
		}
		if i >= 0 {
			state := at.LifecycleStateTerminating
			switch {
			case elapsed >= s.timing.Leave*2/3:
				state = at.LifecycleStateTerminatingProceed
			case elapsed >= s.timing.Leave/3:
				state = at.LifecycleStateTerminatingWait
			}
			s.group.Instances[i].LifecycleState = state
			s.group.Instances[i].HealthStatus = aws.String("Unhealthy")
		}
	}
	for id, l := range s.timeline.Launching {
		elapsed := now.Sub(l.At)
		if elapsed < s.timing.Launch {
			continue
		}
		i := s.member(id)
		if i < 0 {
			s.group.Instances = append(s.group.Instances, at.Instance{InstanceId: aws.String(id), AvailabilityZone: aws.String(l.Zone), LifecycleState: at.LifecycleStatePending, HealthStatus: aws.String("Healthy")})
			s.ec.States[id] = ct.InstanceStateNamePending
			i = len(s.group.Instances) - 1
		}
		if elapsed >= s.timing.Launch+s.timing.Launch/2 {
			s.group.Instances[i].LifecycleState = at.LifecycleStateInService
			s.ec.States[id] = ct.InstanceStateNameRunning
			delete(s.timeline.Launching, id)
		}
	}
}

// finish marks the activity done at end. The caller holds s.mu.
func (s *Scaling) finish(id string, end time.Time) {
	for i := range s.activities {
		if aws.ToString(s.activities[i].ActivityId) == id && s.activities[i].StatusCode == at.ScalingActivityStatusCodeInProgress {
			s.activities[i].StatusCode = at.ScalingActivityStatusCodeSuccessful
			s.activities[i].EndTime = aws.Time(end)
		}
	}
}

// sync locks the group and EC2 view and brings both up to now. The returned
// function unlocks them.
func (s *Scaling) sync() func() {
	s.mu.Lock()
	s.ec.mu.Lock()
	s.advance(s.now())
	return func() {
		s.ec.mu.Unlock()
		s.mu.Unlock()
	}
}
