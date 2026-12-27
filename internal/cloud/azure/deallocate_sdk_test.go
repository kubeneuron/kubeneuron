// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	aks "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Permit only the two AKS reads for the mode and membership checks.
// Any write, Compute call or other lookup fails this test.
type poolReads struct {
	t       *testing.T
	members string
}

func (*poolReads) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "fixture", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func (s *poolReads) Do(r *http.Request) (*http.Response, error) {
	path := "/subscriptions/" + testSub + "/resourceGroups/" + testRG + "/providers/Microsoft.ContainerService/managedClusters/" + testCluster + "/agentPools/" + testPool
	var body string
	switch {
	case r.Method == http.MethodGet && r.URL.Path == path:
		body = `{"properties":{"count":1,"scaleDownMode":"Deallocate","provisioningState":"Succeeded"}}`
	case r.Method == http.MethodGet && r.URL.Path == path+"/machines":
		body = s.members
	default:
		s.t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestAKSDeallocateUsesPoolReads(t *testing.T) {
	ctx := t.Context()
	old := testMachine(1)
	stub := &poolReads{t: t, members: fmt.Sprintf(`{"value":[{"name":%q,"properties":{"resourceId":%q}}]}`, old.Name, old.ResourceID)}
	opts := &arm.ClientOptions{}
	opts.Transport = stub
	factory, err := aks.NewClientFactory(testSub, stub, opts)
	if err != nil {
		t.Fatal(err)
	}
	p := testProvider(newFakeAKS(3))
	p.nodeGroup = testNodeRG
	p.api = &sdkAPI{resourceGroup: testRG, cluster: testCluster, pools: factory.NewAgentPoolsClient(), machines: factory.NewMachinesClient()}
	s := newOperation()
	_, planErr := p.PrepareSuccessor(ctx, s)
	for key, err := range map[string]error{"check-add": p.CheckAddFirst(ctx, s.Instance), "check-remove": p.CheckRemoveFirst(ctx, s.Instance), "replace": p.Replace(ctx, s.Instance), "prepare": planErr} {
		if err == nil || !strings.Contains(err.Error(), deallocateRefusal) {
			t.Errorf("%s: %v", key, err)
		}
	}
	if r, ok := p.CheckRemoveFirst(ctx, s.Instance).(*removefirst.PoolRestriction); !ok || !r.Notify {
		t.Fatal("Deallocate must request a remove-first hold notification")
	}
	s.Pool = testPool
	s.State = map[string]string{stateMachine: old.Name, stateSuccessorMachine: testMachine(4).Name}
	s.Phase = cloud.SuccessorCreated
	s.ProviderID = "azure://" + testInstance(4)
	if got, err := p.ObserveSuccessorReplacement(ctx, s); err != nil || got != addfirst.ListedDeallocate {
		t.Fatalf("add-first: %s %v", got, err)
	}
	if got, err := p.ObserveRemoveFirstDelete(ctx, s.Instance, testPool, old.Name); err != nil || got != removefirst.ListedDeallocate {
		t.Fatalf("remove-first: %s %v", got, err)
	}
	if err := p.DeleteListedMachine(ctx, s.Instance, testPool, old.Name, removefirst.Grow{Pool: testPool, Machine: old.Name, Before: 1, Snapshot: membership{Original: []machine{old}, Autoscaling: true}.encode()}, func() error { return nil }); err == nil {
		t.Fatal("repeat allowed")
	}
	for _, body := range []string{`{}`, `{"value":[{"name":"m","properties":{"resourceId":""}}]}`} {
		stub.members = body
		if got, err := p.ObserveRemoveFirstDelete(ctx, s.Instance, testPool, old.Name); err == nil || got != removefirst.Unknown {
			t.Fatalf("incomplete response: %s %v", got, err)
		}
	}
	stub.members = `{"value":[]}`
	if got, err := p.ObserveRemoveFirstDelete(ctx, s.Instance, testPool, old.Name); err != nil || got != removefirst.Deleted {
		t.Fatalf("gone: %s %v", got, err)
	}
}
