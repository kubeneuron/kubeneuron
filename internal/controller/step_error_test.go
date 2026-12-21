// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/aws/smithy-go"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestStepFailureClassUsesCodesOnly(t *testing.T) {
	const (
		permission = "the request was refused. Check credentials and permissions"
		capacity   = "the request exceeded a quota or the required capacity was unavailable"
		missing    = "the requested resource was not found"
		timeout    = "the step did not finish in time"
		down       = "the service was unavailable"
	)
	gcp := func(reason string) error {
		err := &googleapi.Error{Code: 403, Message: poison, Errors: []googleapi.ErrorItem{{Reason: reason, Message: poison}}}
		wrapped, ok := apierror.FromError(err)
		if !ok {
			t.Fatal("Google HTTP error not recognized")
		}
		return wrapped
	}
	gcpLimit, ok := apierror.FromError(&googleapi.Error{
		Code: 429, Message: poison,
		Body: `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"secret"}]}]}}`,
	})
	if !ok {
		t.Fatal("Google quota error not recognized")
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"AWS access", &smithy.GenericAPIError{Code: "AccessDenied", Message: poison}, permission},
		{"AWS capacity", &smithy.GenericAPIError{Code: "InsufficientInstanceCapacity", Message: poison}, capacity},
		{"AWS instance", &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: poison}, missing},
		{"AWS timeout", &smithy.GenericAPIError{Code: "RequestTimeout", Message: poison}, timeout},
		{"Azure quota", &azcore.ResponseError{ErrorCode: "QuotaExceeded", StatusCode: 403}, capacity},
		{"Azure access", &azcore.ResponseError{ErrorCode: "AuthorizationFailed", StatusCode: 400}, permission},
		{"Azure status", &azcore.ResponseError{ErrorCode: poison, StatusCode: 401}, permission},
		{"Azure missing", &azcore.ResponseError{ErrorCode: poison, StatusCode: 404}, missing},
		{"Azure timeout", &azcore.ResponseError{ErrorCode: poison, StatusCode: 504}, timeout},
		{"Google typed quota on 429", gcpLimit, capacity},
		{"Google untyped limit", &googleapi.Error{Code: 429, Message: "QuotaExceeded"}, ""},
		{"Google quota on 403", gcp("quotaExceeded"), capacity},
		{"Google permissions", gcp("insufficientPermissions"), permission},
		{"Google unavailable", &googleapi.Error{Code: 503, Message: poison}, down},
		{"gRPC missing", status.Error(codes.NotFound, poison), missing},
		{"gRPC no answer", status.Error(codes.Unavailable, poison), down},
		{"gRPC access", status.Error(codes.PermissionDenied, poison), permission},
		{"gRPC timeout", status.Error(codes.DeadlineExceeded, poison), timeout},
		{"Kubernetes access", apierrors.NewUnauthorized(poison), permission},
		{"Kubernetes timeout", apierrors.NewTimeoutError(poison, 1), timeout},
		{"network timeout", &net.DNSError{Err: poison, IsTimeout: true}, timeout},
		{"specific refusal", errors.Join(cloud.ErrReplacementCapacity, gcp("quotaExceeded")), "the cloud did not give a machine for the replacement (capacity or quota), and nothing was deleted"},
		{"free text", errors.New("AccessDenied 404 timeout quotaExceeded " + poison), ""},
		{"unknown code", &smithy.GenericAPIError{Code: "AccessDenied " + poison, Message: "QuotaExceeded"}, ""},
		{"Google rate limit", gcp("rateLimitExceeded"), ""},
		{"gRPC ambiguous", status.Error(codes.ResourceExhausted, "quotaExceeded"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("%s: %w", poison, tc.err)
			wantSaid := "step failed"
			wantDetail := tc.want
			if tc.want == "" {
				wantDetail = "the step returned an error"
			} else {
				wantSaid += ": " + tc.want
			}
			if got := failedStepResult(err); got != wantDetail {
				t.Errorf("result = %q, want %q", got, wantDetail)
			}
			f := errorFailure("step failed", err, "")
			if f.said != wantSaid || f.cause() != "step failed: "+wantDetail {
				t.Errorf("channel = %q, detail = %q", f.said, f.cause())
			}
		})
	}
}

func TestMutationFailureKeepsOutcomeAndClass(t *testing.T) {
	outcome := &mutation.Failure{Reason: "the resize did not complete", Cause: &azcore.ResponseError{StatusCode: 403, ErrorCode: poison}}
	const want = "the resize did not complete: the request was refused. Check credentials and permissions"
	if got := stepFailureDetail(outcome); got != want {
		t.Fatalf("detail = %q, want %q", got, want)
	}
	c := &Controller{}
	err := c.cloudMutationFailure("inc-1", "platform.replace_node", outcome)
	f := errorFailure("step failed", err, "")
	if f.said != "step failed: "+want+cloudLogHint || f.cause() != "step failed: platform.replace_node: "+want+cloudLogHint || f.mutationOutcome != want {
		t.Fatalf("failure = %+v", f)
	}
}
