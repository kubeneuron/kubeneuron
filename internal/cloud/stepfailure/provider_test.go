// SPDX-License-Identifier: Apache-2.0

package stepfailure

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/aws/smithy-go"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Each provider's "not found" codes, and only those, read as a resource that
// was not found.
func TestOnlyNotFoundCodesReadAsNotFound(t *testing.T) {
	aws := func(code string) error { return &smithy.GenericAPIError{Code: code} }
	azure := func(code string, status int) error {
		return &azcore.ResponseError{ErrorCode: code, StatusCode: status}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"AWS resource", aws("ResourceNotFound"), NotFound},
		{"AWS resource exception", aws("ResourceNotFoundException"), NotFound},
		{"AWS instance ID", aws("InvalidInstanceID.NotFound"), NotFound},
		{"AWS throttling", aws("ThrottlingException"), ""},
		{"AWS malformed ID", aws("InvalidInstanceID.Malformed"), ""},
		{"AWS denied", aws("AccessDenied"), Permission},
		// The code alone is enough: these answers carry no 404.
		{"Azure resource", azure("ResourceNotFound", 0), NotFound},
		{"Azure resource group", azure("ResourceGroupNotFound", 0), NotFound},
		{"Azure status", azure("", http.StatusNotFound), NotFound},
		{"Azure internal error", azure("InternalServerError", http.StatusInternalServerError), ""},
		{"Azure conflict", azure("Conflict", http.StatusConflict), ""},
		{"Google HTTP not found", &googleapi.Error{Code: http.StatusNotFound}, NotFound},
		{"Google HTTP internal error", &googleapi.Error{Code: http.StatusInternalServerError}, ""},
		{"Google HTTP gone", &googleapi.Error{Code: http.StatusGone}, ""},
		{"gRPC not found", status.Error(codes.NotFound, "asked for"), NotFound},
		{"gRPC internal", status.Error(codes.Internal, "asked for"), ""},
		{"gRPC unknown", status.Error(codes.Unknown, "asked for"), ""},
		{"gRPC unavailable", status.Error(codes.Unavailable, "asked for"), Unavailable},
		{"text only", errors.New("404 not found"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FromProvider(fmt.Errorf("step: %w", tc.err)); got != tc.want {
				t.Fatalf("explanation %q, want %q", got, tc.want)
			}
		})
	}
}
