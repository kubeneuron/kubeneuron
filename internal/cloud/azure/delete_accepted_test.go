// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azcloud "github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	aks "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

type testCredential struct{}

func (testCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// Azure accepted the delete once it answered the request with its operation:
// an operation that then fails, or whose end is not read, is an accepted
// delete. A refused request, one Azure failed to answer and one whose answer
// was lost are not.
func TestDeleteMachinesTellsAnAcceptedDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		// answer is the status of the answer to the request, 0 a connection
		// lost before it; operation is what reading its operation answers.
		answer    int
		operation string
		ok        bool
		accepted  bool
		refused   bool
	}{
		{name: "done", answer: http.StatusAccepted, operation: `{"status":"Succeeded"}`, ok: true},
		{name: "operation failed", answer: http.StatusAccepted, operation: `{"status":"Failed","error":{"code":"InternalOperationError","message":"failed"}}`, accepted: true},
		{name: "operation not read", answer: http.StatusAccepted, accepted: true},
		{name: "refused", answer: http.StatusForbidden, refused: true},
		{name: "server error", answer: http.StatusInternalServerError},
		{name: "connection lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deleteMachines") && tc.answer == 0:
					if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
						_ = conn.Close()
					}
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deleteMachines"):
					if tc.answer == http.StatusAccepted {
						w.Header().Set("Azure-AsyncOperation", srv.URL+"/operations/operation-1")
					}
					w.WriteHeader(tc.answer)
					_, _ = fmt.Fprint(w, `{}`)
				case r.Method == http.MethodGet && r.URL.Path == "/operations/operation-1" && tc.operation != "":
					_, _ = fmt.Fprint(w, tc.operation)
				default:
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer srv.Close()
			opts := &arm.ClientOptions{ClientOptions: policy.ClientOptions{
				Cloud: azcloud.Configuration{Services: map[azcloud.ServiceName]azcloud.ServiceConfiguration{
					azcloud.ResourceManager: {Endpoint: srv.URL, Audience: "test"},
				}},
				Retry:     policy.RetryOptions{MaxRetries: -1},
				Transport: srv.Client(),
			}, DisableRPRegistration: true}
			pools, err := aks.NewAgentPoolsClient("subscription", testCredential{}, opts)
			if err != nil {
				t.Fatal(err)
			}
			api := &sdkAPI{resourceGroup: "group", cluster: "cluster", pools: pools, pollFrequency: time.Second}
			err = api.DeleteMachines(t.Context(), "gpu", []string{"machine-1"})
			if (err == nil) != tc.ok || errors.Is(err, addfirst.ErrAccepted) != tc.accepted || errors.Is(err, removefirst.ErrRefused) != tc.refused {
				t.Fatalf("err = %v; want ok %t, accepted %t, refused %t", err, tc.ok, tc.accepted, tc.refused)
			}
			if tc.accepted && strings.Contains(err.Error(), addfirst.ErrAccepted.Error()) {
				t.Fatalf("err = %v; want the operation's error, as it reads", err)
			}
			if answer := (*azcore.ResponseError)(nil); tc.accepted && !errors.As(err, &answer) {
				t.Fatalf("err = %v; want the operation's own error in it", err)
			}
		})
	}
}
