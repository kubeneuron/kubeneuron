// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	aks "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// failedLists are answers to a list of a pool's machines that do not give
// the list. None of them says that a machine is gone.
var failedLists = []struct {
	name string
	err  error
}{
	{"not found", &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "ResourceNotFound"}},
	{"forbidden", &azcore.ResponseError{StatusCode: http.StatusForbidden, ErrorCode: "AuthorizationFailed"}},
	{"internal error", &azcore.ResponseError{StatusCode: http.StatusInternalServerError}},
	{"deadline", context.DeadlineExceeded},
	{"transport", errors.New("connection reset by peer")},
}

// A pool whose machines could not be listed is neither a removed machine nor
// a finished replacement, and its tag stays.
func TestAFailedMachineListIsNotAGoneMachine(t *testing.T) {
	for _, tc := range failedLists {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAKS(3)
			p := testProvider(f)
			s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
			pl, err := f.Pool(t.Context(), testPool)
			if err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			f.onMachines = func() error { return tc.err }
			if err := p.checkGone(t.Context(), testPool, testMachine(1), 0); !errors.Is(err, tc.err) {
				t.Errorf("check of the removed machine = %v, want the error of the list", err)
			}
			if err := p.finish(t.Context(), testPool, pl, addPlan(s)); !errors.Is(err, tc.err) || !errors.Is(err, cloud.ErrNeedsOperator) {
				t.Errorf("finish = %v, want the error of the list for an operator", err)
			}
			if got, err := p.ObserveSuccessorReplacement(t.Context(), s); got != addfirst.Unknown || !errors.Is(err, tc.err) {
				t.Errorf("observation %q, %v; want unknown with the error of the list", got, err)
			}
			if len(f.calls) != 0 {
				t.Errorf("wrote %q", f.calls)
			}
		})
	}
}

// A machine is gone only when neither its name nor its instance is listed.
func TestAMachineListedByEitherIdentifierIsNotGone(t *testing.T) {
	old := testMachine(1)
	for _, tc := range []struct {
		name   string
		listed machine
		gone   bool
	}{
		{"name and instance", old, false},
		{"name only", machine{Name: strings.ToUpper(old.Name), ResourceID: testMachine(9).ResourceID}, false},
		{"instance only", machine{Name: testMachine(9).Name, ResourceID: strings.ToUpper(old.ResourceID)}, false},
		{"neither", testMachine(9), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAKS(3)
			f.machines[1] = tc.listed
			if err := testProvider(f).checkGone(t.Context(), testPool, old, 3); (err == nil) != tc.gone {
				t.Fatalf("check of the removed machine = %v, want gone %t", err, tc.gone)
			}
		})
	}
}

// machinePages answers the first page of a pool's machines and fails the
// second with status, unless it is 200.
type machinePages struct {
	first, second string
	status        int
}

func (s machinePages) Do(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, s.first
	if r.URL.Query().Get("page") == "2" {
		status, body = s.status, s.second
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// A list with a page that failed is no list: the machines of that page would
// read as gone.
func TestAFailedPageIsNotAShorterMachineList(t *testing.T) {
	item := func(m machine) string {
		return fmt.Sprintf(`{"name":%q,"properties":{"resourceId":%q}}`, m.Name, m.ResourceID)
	}
	first := fmt.Sprintf(`{"value":[%s],"nextLink":"https://management.azure.com/machines?page=2"}`, item(testMachine(0)))
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			opts := &arm.ClientOptions{}
			opts.Transport = machinePages{first: first, second: fmt.Sprintf(`{"value":[%s]}`, item(testMachine(1))), status: status}
			opts.Retry = policy.RetryOptions{MaxRetries: -1}
			factory, err := aks.NewClientFactory(testSub, &poolReads{t: t}, opts)
			if err != nil {
				t.Fatal(err)
			}
			api := &sdkAPI{resourceGroup: testRG, cluster: testCluster, machines: factory.NewMachinesClient()}
			got, err := api.Machines(t.Context(), testPool)
			if status == http.StatusOK {
				if err != nil || len(got) != 2 {
					t.Fatalf("machines %v, %v; want both pages", got, err)
				}
				return
			}
			var answer *azcore.ResponseError
			if len(got) != 0 || !errors.As(err, &answer) || answer.StatusCode != status {
				t.Fatalf("machines %v, %v; want only the error of the second page", got, err)
			}
		})
	}
}

// An instance the pool does not list is refused as missing, and only that
// one.
func TestAddFirstTellsAnInstanceMissingFromThePool(t *testing.T) {
	p := testProvider(newFakeAKS(3))
	if err := p.CheckAddFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("listed instance: %v", err)
	}
	var refusal *cloud.PoolRefusal
	if err := p.CheckAddFirst(t.Context(), testInstance(77)); !errors.As(err, &refusal) || refusal.Code != cloud.PoolInstanceMissing {
		t.Fatalf("unlisted instance: %v, want the refusal of a missing instance", err)
	}
}

// A release that finds the old machine gone from a pool that is not back at
// its size says so, and keeps the successor.
func TestReleaseSaysThatTheOldMachineIsNoLongerListed(t *testing.T) {
	f := newFakeAKS(3)
	p := testProvider(f)
	s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
	f.machines = append(f.machines[:1], f.machines[2:]...)
	f.calls = nil
	err := p.ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || !strings.Contains(err.Error(), "is no longer in agent pool") || len(f.calls) != 0 {
		t.Fatalf("release = %v, writes %q; want the old machine named as gone and no write", err, f.calls)
	}
}
