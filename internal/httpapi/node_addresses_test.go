// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	poisonSSHAddr = "198.51.100.7:22"
	poisonBMCAddr = "bmc-poison.example.invalid"
)

type addressedNodesOperator struct{ *fakeOperator }

func addressedNode() *types.Node {
	return &types.Node{Name: "gpu-a", Platform: "baremetal", SSHAddr: poisonSSHAddr, BMCAddr: poisonBMCAddr}
}

func (addressedNodesOperator) Nodes(context.Context) ([]*types.Node, error) {
	return []*types.Node{addressedNode()}, nil
}

func (addressedNodesOperator) Node(context.Context, string) (*types.Node, error) {
	return addressedNode(), nil
}

// The node routes leave out the SSH and BMC addresses of the bare-metal
// inventory, and keep the rest of the node.
func TestNodeRoutesLeaveOutNodeAddresses(t *testing.T) {
	server := operatorServer(addressedNodesOperator{&fakeOperator{}}, "secret")
	for _, path := range []string{"/api/v1/nodes", "/api/v1/nodes/gpu-a"} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, `"gpu-a"`) || !strings.Contains(body, `"baremetal"`) ||
			strings.Contains(body, poisonSSHAddr) || strings.Contains(body, poisonBMCAddr) ||
			strings.Contains(body, "ssh_addr") || strings.Contains(body, "bmc_addr") {
			t.Fatalf("GET %s = %d %s", path, rec.Code, body)
		}
	}
}

func TestWithoutNodeAddressesLeavesTheStoredNode(t *testing.T) {
	node := addressedNode()
	if got := withoutNodeAddresses(node); got.SSHAddr != "" || got.BMCAddr != "" || node.SSHAddr != poisonSSHAddr || node.BMCAddr != poisonBMCAddr {
		t.Fatalf("got %+v, node %+v", got, node)
	}
	if withoutNodeAddresses(nil) != nil {
		t.Fatal("nil node")
	}
}
