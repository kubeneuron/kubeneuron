// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	container "cloud.google.com/go/container/apiv1"
	"cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/cloudid"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// cluster is what this package reads from a GKE cluster.
type cluster struct {
	Autopilot bool
	Pools     []nodePool
}

func (c cluster) pool(name string) (nodePool, bool) {
	for _, pl := range c.Pools {
		if pl.Name == name {
			return pl, true
		}
	}
	return nodePool{}, false
}

// nodePool is one GKE node pool and the managed instance groups behind it,
// one per zone.
type nodePool struct {
	Name        string
	Autoscaling bool
	AutoRepair  bool
	// InitialNodeCount is the node count per zone GKE has on record: the
	// count the pool was created with or last resized to through GKE. A
	// delete from the pool's instance group leaves it as it was.
	InitialNodeCount int32
	Groups           []groupRef
}

// groupRef names a zonal managed instance group.
type groupRef struct {
	project, zone, name string
}

// url is the group's partial URL, as a node pool lists it.
func (g groupRef) url() string {
	return fmt.Sprintf("projects/%s/zones/%s/instanceGroupManagers/%s", g.project, g.zone, g.name)
}

func (g groupRef) instance(name string) instance {
	return instance{project: g.project, zone: g.zone, name: name}
}

var groupURL = regexp.MustCompile(`(?:^|/)projects/([^/]+)/zones/([^/]+)/instanceGroup(?:Manager)?s/([^/]+)$`)

func parseGroup(url string) (groupRef, error) {
	m := groupURL.FindStringSubmatch(url)
	if m == nil {
		return groupRef{}, fmt.Errorf("%q is not a zonal instance group", url)
	}
	return groupRef{project: m[1], zone: m[2], name: m[3]}, nil
}

// group is a managed instance group's size and whether it has settled.
type group struct {
	TargetSize int32
	Stable     bool
}

// member is one managed instance of a group. Errors are the codes of its last
// creation attempt, and Messages their messages, in the same order.
type member struct {
	Name     string
	Action   string // currentAction: NONE once the instance is up
	Status   string // instanceStatus: RUNNING once the VM runs
	Errors   []string
	Messages []string
}

// vm is what this package reads from a Compute Engine instance.
type vm struct {
	Labels map[string]string
	// Status is Compute Engine's name for the instance's state, as RUNNING.
	Status string
	// Maintenance is the instance's upcoming host maintenance, if any.
	Maintenance string
}

// operation is one GKE operation of the cluster's location. Target is its
// target link; Error the code and message of a failed one.
type operation struct {
	Name, Type, Status, Target string
	// Start is when GKE started the operation; zero if it did not say.
	Start     time.Time
	ErrorCode codes.Code
	Error     string
}

const (
	opDone       = "DONE"
	opAutoRepair = "AUTO_REPAIR_NODES"
	opSetSize    = "SET_NODE_POOL_SIZE"
)

// gkeAPI is every Google Cloud call this package makes. It is an interface so
// tests substitute a fake and no test ever reaches Google Cloud. Node pool
// sizes change only through GKE; the only Compute Engine change is deleting a
// named instance from its pool's group.
type gkeAPI interface {
	Cluster(ctx context.Context) (cluster, error)
	// Instance reads a VM; a missing one is errGone.
	Instance(ctx context.Context, in instance) (vm, error)
	Group(ctx context.Context, g groupRef) (group, error)
	Members(ctx context.Context, g groupRef) ([]member, error)
	// Operations lists the GKE operations of the cluster's location.
	Operations(ctx context.Context) ([]operation, error)
	// Operation reads a GKE operation; a missing one is errNoOperation.
	Operation(ctx context.Context, name string) (operation, error)
	// SetPoolSize asks GKE to set the node count of every zone of a pool and
	// returns the operation without waiting for it.
	SetPoolSize(ctx context.Context, pool string, size int32) (string, error)
	// DeleteInstances deletes the named members of a group, which shrinks it
	// by as many, and waits for Compute Engine to finish. requestID makes a
	// resent request the same request.
	DeleteInstances(ctx context.Context, g groupRef, names []string, requestID string) error
	// Permissions returns which of the permissions the caller has on the
	// project.
	Permissions(ctx context.Context, permissions []string) ([]string, error)
}

// unavailableAPI stands in for the Google SDK when the controller has no
// credential: every call fails with why.
type unavailableAPI struct{ err error }

func (u unavailableAPI) Cluster(context.Context) (cluster, error)       { return cluster{}, u.err }
func (u unavailableAPI) Instance(context.Context, instance) (vm, error) { return vm{}, u.err }
func (u unavailableAPI) Group(context.Context, groupRef) (group, error) { return group{}, u.err }
func (u unavailableAPI) Members(context.Context, groupRef) ([]member, error) {
	return nil, u.err
}
func (u unavailableAPI) Operations(context.Context) ([]operation, error) { return nil, u.err }
func (u unavailableAPI) Operation(context.Context, string) (operation, error) {
	return operation{}, u.err
}
func (u unavailableAPI) SetPoolSize(context.Context, string, int32) (string, error) {
	return "", u.err
}
func (u unavailableAPI) DeleteInstances(context.Context, groupRef, []string, string) error {
	return u.err
}
func (u unavailableAPI) Permissions(context.Context, []string) ([]string, error) { return nil, u.err }

// sdkAPI implements gkeAPI over the Google Cloud client libraries.
type sdkAPI struct {
	settings
	clusters  *container.ClusterManagerClient
	instances *compute.InstancesClient
	groups    *compute.InstanceGroupManagersClient
	projects  *resourcemanager.ProjectsClient
}

func (a *sdkAPI) clusterName() string {
	return fmt.Sprintf("projects/%s/locations/%s/clusters/%s", a.project, a.location, a.cluster)
}

func (a *sdkAPI) Cluster(ctx context.Context) (cluster, error) {
	out, err := a.clusters.GetCluster(ctx, &containerpb.GetClusterRequest{Name: a.clusterName()})
	if err != nil {
		return cluster{}, err
	}
	c := cluster{Autopilot: out.GetAutopilot().GetEnabled()}
	for _, np := range out.GetNodePools() {
		pl := nodePool{
			Name:             np.GetName(),
			Autoscaling:      np.GetAutoscaling().GetEnabled(),
			AutoRepair:       np.GetManagement().GetAutoRepair(),
			InitialNodeCount: np.GetInitialNodeCount(),
		}
		for _, url := range np.GetInstanceGroupUrls() {
			g, err := parseGroup(url)
			if err != nil {
				return cluster{}, fmt.Errorf("node pool %s: %w", pl.Name, err)
			}
			pl.Groups = append(pl.Groups, g)
		}
		c.Pools = append(c.Pools, pl)
	}
	return c, nil
}

func (a *sdkAPI) Instance(ctx context.Context, in instance) (vm, error) {
	out, err := a.instances.Get(ctx, &computepb.GetInstanceRequest{Project: in.project, Zone: in.zone, Instance: in.name})
	if notFound(err) {
		return vm{}, errGone
	}
	if err != nil {
		return vm{}, err
	}
	v := vm{Labels: out.GetLabels(), Status: out.GetStatus()}
	if m := out.GetResourceStatus().GetUpcomingMaintenance(); m != nil {
		v.Maintenance = strings.TrimSpace(m.GetType() + " " + m.GetWindowStartTime())
		if v.Maintenance == "" {
			v.Maintenance = "scheduled"
		}
	}
	return v, nil
}

func (a *sdkAPI) Group(ctx context.Context, g groupRef) (group, error) {
	out, err := a.groups.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: g.project, Zone: g.zone, InstanceGroupManager: g.name})
	if err != nil {
		return group{}, err
	}
	return group{TargetSize: out.GetTargetSize(), Stable: out.GetStatus().GetIsStable()}, nil
}

func (a *sdkAPI) Members(ctx context.Context, g groupRef) ([]member, error) {
	var all []member
	var project string
	it := a.groups.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: g.project, Zone: g.zone, InstanceGroupManager: g.name})
	for {
		mi, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return all, nil
		}
		if err != nil {
			return nil, err
		}
		if mi.GetInstance() != "" && project == "" {
			project, err = a.memberProject(ctx, g)
			if err != nil {
				return nil, err
			}
		}
		name, err := groupMemberName(g, project, mi.GetName(), mi.GetInstance())
		if err != nil {
			return nil, err
		}
		m := member{Name: name, Action: mi.GetCurrentAction(), Status: mi.GetInstanceStatus()}
		for _, e := range mi.GetLastAttempt().GetErrors().GetErrors() {
			m.Errors = append(m.Errors, e.GetCode())
			m.Messages = append(m.Messages, e.GetMessage())
		}
		all = append(all, m)
	}
}

var projectNumber = regexp.MustCompile("^[1-9][0-9]*$")

// ListManagedInstances omits the group's own URL. Read it once per list
// with URLs. Compute may use a project number in both links even when
// asked for the group by project ID. Never change the delete target.
func (a *sdkAPI) memberProject(ctx context.Context, g groupRef) (string, error) {
	out, err := a.groups.Get(ctx, &computepb.GetInstanceGroupManagerRequest{
		Project: g.project, Zone: g.zone, InstanceGroupManager: g.name,
	})
	if err != nil {
		return "", err
	}
	link := out.GetSelfLink()
	ref, err := parseGroup(link)
	if err != nil || !resourcePathMatches(link, ref.url()) || ref.zone != g.zone || ref.name != g.name {
		return "", mutation.ErrGroupIdentity
	}
	if ref.project != g.project && (projectNumber.MatchString(g.project) || !projectNumber.MatchString(ref.project)) {
		return "", mutation.ErrGroupIdentity
	}
	return ref.project, nil
}

func resourcePathMatches(link, expected string) bool {
	_, relative, ok := strings.Cut("/"+link, "/projects/")
	return ok && !strings.ContainsAny(link, "?#") && "projects/"+relative == expected
}

// A name alone is valid. For URLs require the same project spelling as
// the group's self link. A mixed ID/number pair cannot prove membership.
func groupMemberName(g groupRef, project, name, path string) (string, error) {
	if name == "" {
		name = path[strings.LastIndex(path, "/")+1:]
	}
	if !gceInstance.MatchString(g.instance(name).id()) {
		return "", mutation.ErrGroupIdentity
	}
	if path != "" {
		g.project = project
		if project == "" || !resourcePathMatches(path, g.instancePath(name)) {
			return "", mutation.ErrGroupIdentity
		}
	}
	return name, nil
}

// Plans for large groups may omit the original member list.
func (g groupRef) matchesOriginal(old instance, original string) bool {
	return old.project == g.project && old.zone == g.zone &&
		(original == "" || original == noMembers || slices.Contains(strings.Split(original, ","), old.name))
}

func (g groupRef) instancePath(name string) string {
	return fmt.Sprintf("projects/%s/zones/%s/instances/%s", g.project, g.zone, name)
}

func toOperation(op *containerpb.Operation) operation {
	o := operation{Name: op.GetName(), Type: op.GetOperationType().String(), Status: op.GetStatus().String(), Target: op.GetTargetLink()}
	if t, err := time.Parse(time.RFC3339Nano, op.GetStartTime()); err == nil {
		o.Start = t
	}
	if e := op.GetError(); e != nil && e.GetCode() != 0 {
		o.ErrorCode, o.Error = codes.Code(e.GetCode()), e.GetMessage()
	}
	return o
}

func (a *sdkAPI) Operations(ctx context.Context) ([]operation, error) {
	out, err := a.clusters.ListOperations(ctx, &containerpb.ListOperationsRequest{Parent: fmt.Sprintf("projects/%s/locations/%s", a.project, a.location)})
	if err != nil {
		return nil, err
	}
	if len(out.GetMissingZones()) > 0 {
		return nil, fmt.Errorf("GKE could not list operations in zones %s", strings.Join(out.GetMissingZones(), ", "))
	}
	ops := make([]operation, 0, len(out.GetOperations()))
	for _, op := range out.GetOperations() {
		ops = append(ops, toOperation(op))
	}
	return ops, nil
}

func (a *sdkAPI) Operation(ctx context.Context, name string) (operation, error) {
	op, err := a.clusters.GetOperation(ctx, &containerpb.GetOperationRequest{Name: fmt.Sprintf("projects/%s/locations/%s/operations/%s", a.project, a.location, name)})
	if notFound(err) {
		return operation{}, errNoOperation
	}
	if err != nil {
		return operation{}, err
	}
	return toOperation(op), nil
}

func (a *sdkAPI) SetPoolSize(ctx context.Context, pool string, size int32) (string, error) {
	op, err := a.clusters.SetNodePoolSize(ctx, &containerpb.SetNodePoolSizeRequest{Name: a.clusterName() + "/nodePools/" + pool, NodeCount: size})
	if err != nil {
		return "", err
	}
	return op.GetName(), nil
}

func (a *sdkAPI) DeleteInstances(ctx context.Context, g groupRef, names []string, requestID string) error {
	urls := make([]string, 0, len(names))
	for _, n := range names {
		urls = append(urls, g.instancePath(n))
	}
	op, err := a.groups.DeleteInstances(ctx, &computepb.DeleteInstancesInstanceGroupManagerRequest{
		Project: g.project, Zone: g.zone, InstanceGroupManager: g.name, RequestId: &requestID,
		InstanceGroupManagersDeleteInstancesRequestResource: &computepb.InstanceGroupManagersDeleteInstancesRequest{Instances: urls},
	})
	if err != nil {
		return refused(err)
	}
	return addfirst.Accepted(op.Wait(ctx))
}

// refusal is the answer to a request Compute Engine did not accept. It reads
// as the answer, and is removefirst.ErrRefused as well.
type refusal struct{ err error }

func (r refusal) Error() string   { return r.err.Error() }
func (r refusal) Unwrap() []error { return []error{removefirst.ErrRefused, r.err} }

// refused marks the answer to a request that Compute Engine refused: a 4xx
// other than a timeout, so nothing it asked for will happen. Any other error,
// a 5xx, a timeout or a lost connection, leaves open whether it was accepted.
func refused(err error) error {
	if notAccepted(err) {
		return refusal{err}
	}
	return err
}

// notAccepted reports whether err is a cloud's answer that it refused the
// request; see refused.
func notAccepted(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code >= 400 && ge.Code < 500 && ge.Code != http.StatusRequestTimeout
}

func (a *sdkAPI) Permissions(ctx context.Context, permissions []string) ([]string, error) {
	out, err := a.projects.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: "projects/" + a.project, Permissions: permissions})
	if err != nil {
		return nil, err
	}
	return out.GetPermissions(), nil
}

// disabledService names the Google API that err says is disabled in the
// project, if it says so.
func disabledService(err error) (string, bool) {
	var ae *apierror.APIError
	if !errors.As(err, &ae) || ae.Reason() != "SERVICE_DISABLED" {
		return "", false
	}
	if service := ae.Metadata()["service"]; service != "" {
		return cloudid.Show(service, "an unknown service"), true
	}
	return "a Google API the controller calls", true
}

func notFound(err error) bool {
	var ae *apierror.APIError
	return errors.As(err, &ae) && (ae.HTTPCode() == http.StatusNotFound || ae.GRPCStatus().Code() == codes.NotFound)
}

// capacityCodes are the Compute Engine error codes of a creation attempt that
// found no capacity or quota.
var capacityCodes = []string{
	"ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS",
	"QUOTA_EXCEEDED", "RESOURCE_POOL_EXHAUSTED", "STOCKOUT",
}

func capacityCode(code string) bool { return slices.Contains(capacityCodes, code) }

// capacityError is a GKE or Compute Engine call refused for quota or
// capacity. A rate limit, which the same status codes report, is neither: it
// is an ordinary error, retried.
func capacityFailure(err error) *capacityreason.Failure {
	var ae *apierror.APIError
	if !errors.As(err, &ae) {
		return nil
	}
	reasons := []string{ae.Reason()}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		for _, item := range ge.Errors {
			reasons = append(reasons, item.Reason)
		}
	}
	var failure *capacityreason.Failure
	for _, r := range reasons {
		norm := strings.ToUpper(strings.ReplaceAll(r, "_", ""))
		switch {
		case strings.Contains(norm, "RATELIMIT"):
			return nil
		case strings.Contains(norm, "QUOTA"), strings.Contains(norm, "RESOURCEPOOLEXHAUSTED"), strings.Contains(norm, "STOCKOUT"):
			reason := CapacityReason(r)
			if norm == "QUOTAEXCEEDED" {
				reason = capacityreason.Quota
			}
			if failure == nil || failure.Reason == capacityreason.Unspecified {
				failure = &capacityreason.Failure{Reason: reason, Cause: err}
			}
		}
	}
	return failure
}
