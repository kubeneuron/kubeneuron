// SPDX-License-Identifier: Apache-2.0

// Package stepfailure classifies typed dependency errors for the audit and notifications.
package stepfailure

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/aws/smithy-go"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Fixed explanations shared by provider and local step failures.
const (
	Permission  = "the request was refused. Check credentials and permissions"
	Capacity    = "the request exceeded a quota or the required capacity was unavailable"
	NotFound    = "the requested resource was not found"
	Timeout     = "the step did not finish in time"
	Unavailable = "the service was unavailable"
)

// FromProvider returns a fixed explanation, or "" for an unknown cause.
// Never use the text of an error, status line or response body.
func FromProvider(err error) string {
	var aws smithy.APIError
	if errors.As(err, &aws) {
		switch aws.ErrorCode() {
		case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation", "UnauthorizedException", "AuthFailure":
			return Permission
		case "InsufficientInstanceCapacity", "InstanceLimitExceeded", "VcpuLimitExceeded",
			"InsufficientFreeAddresses", "IpNotAvailable", "EniLimitReached":
			return Capacity
		case "ResourceNotFound", "ResourceNotFoundException", "InvalidInstanceID.NotFound":
			return NotFound
		case "RequestTimeout", "RequestTimeoutException":
			return Timeout
		case "ServiceUnavailable", "ServiceUnavailableException":
			return Unavailable
		}
	}
	var azure *azcore.ResponseError
	if errors.As(err, &azure) {
		switch strings.ToLower(azure.ErrorCode) {
		case "authorizationfailed", "linkedauthorizationfailed", "authenticationfailed":
			return Permission
		case "quotaexceeded", "insufficientvcpuquota", "resourcegroupquotaexceeded",
			"allocationfailed", "zonalallocationfailed", "skunotavailable",
			"overconstrainedallocationrequest", "overconstrainedzonalallocationrequest",
			"akscapacityerror", "akscapacityheavyusage", "subnetisfull", "insufficientsubnetsize", "publicipcountlimitreached":
			return Capacity
		case "resourcenotfound", "resourcegroupnotfound":
			return NotFound
		}
		return httpErrorKind(azure.StatusCode)
	}
	var gax *apierror.APIError
	if errors.As(err, &gax) {
		if gax.Details().QuotaFailure != nil {
			return Capacity
		}
		if kind := googleReasonKind(gax.Reason()); kind != "" {
			return kind
		}
	}
	var google *googleapi.Error
	if errors.As(err, &google) {
		// A Google 403 can also report a rate limit or a quota. Prefer
		// the structured reason and leave an unknown reason unclassified.
		for _, item := range google.Errors {
			if kind := googleReasonKind(item.Reason); kind != "" {
				return kind
			}
		}
		if google.Code == http.StatusForbidden && (len(google.Errors) > 0 || gax != nil && gax.Reason() != "") {
			return ""
		}
		return httpErrorKind(google.Code)
	}
	var grpc interface{ GRPCStatus() *status.Status }
	if errors.As(err, &grpc) {
		switch grpc.GRPCStatus().Code() {
		case codes.PermissionDenied, codes.Unauthenticated:
			return Permission
		case codes.NotFound:
			return NotFound
		case codes.DeadlineExceeded:
			return Timeout
		case codes.Unavailable:
			return Unavailable
		}
	}
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		return httpErrorKind(response.HTTPStatusCode())
	}
	return ""
}

func googleReasonKind(reason string) string {
	switch reason {
	case "forbidden", "insufficientPermissions", "IAM_PERMISSION_DENIED", "PERMISSION_DENIED":
		return Permission
	case "quotaExceeded", "QUOTA_EXCEEDED", "GCE_QUOTA_EXCEEDED", "RESOURCE_POOL_EXHAUSTED",
		"ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS",
		"REGION_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", "POOL_CAPACITY_INSUFFICIENT", "STOCKOUT", "GCE_STOCKOUT":
		return Capacity
	}
	return ""
}

func httpErrorKind(code int) string {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return Permission
	case http.StatusNotFound:
		return NotFound
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return Timeout
	case http.StatusServiceUnavailable:
		return Unavailable
	}
	return ""
}
