// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

type lostUpdateResponse struct {
	t              *testing.T
	tokens         map[string]bool
	cluster, group string
	replayErr      error
}

func (f *lostUpdateResponse) UpdateNodegroupConfig(_ context.Context, in *eks.UpdateNodegroupConfigInput, _ ...func(*eks.Options)) (*eks.UpdateNodegroupConfigOutput, error) {
	f.t.Helper()
	cfg := in.ScalingConfig
	if sdk.ToString(in.ClusterName) != f.cluster || sdk.ToString(in.NodegroupName) != f.group || cfg == nil || sdk.ToInt32(cfg.DesiredSize) != 3 || cfg.MinSize != nil || cfg.MaxSize != nil {
		f.t.Fatalf("unexpected scaling request: %+v", in)
	}
	token := sdk.ToString(in.ClientRequestToken)
	if token == "" {
		f.t.Fatal("missing idempotency token")
	}
	if !f.tokens[token] {
		f.tokens[token] = true
		return nil, errors.New("response lost")
	}
	if f.replayErr != nil {
		return nil, f.replayErr
	}
	return &eks.UpdateNodegroupConfigOutput{Update: &et.Update{Id: sdk.String("update-id"), Type: et.UpdateTypeConfigUpdate, Params: []et.UpdateParam{{Type: et.UpdateParamTypeDesiredSize, Value: sdk.String("3")}}, CreatedAt: sdk.Time(time.Unix(1000, 0))}}, nil
}

func TestRequestSuccessorReplaysLostResponse(t *testing.T) {
	client := &lostUpdateResponse{t: t, tokens: map[string]bool{}, cluster: "cluster", group: "workers"}
	plan := cloud.Successor{RequestedAt: time.Unix(990, 0), Operation: "op", Phase: cloud.SuccessorPlanned, State: map[string]string{"cluster": "cluster", "before": "2", "nodegroup": "workers"}}
	if _, err := requestSuccessor(t.Context(), client, "different-cluster", plan); !errors.Is(err, cloud.ErrNeedsOperator) || len(client.tokens) != 0 {
		t.Fatalf("cluster mismatch: %v", err)
	}
	if got, err := requestSuccessor(t.Context(), client, "cluster", plan); err == nil || got.Phase != cloud.SuccessorPlanned {
		t.Fatalf("first request: %+v %v", got, err)
	}
	got, err := requestSuccessor(t.Context(), client, "cluster", plan)
	if err != nil || got.Phase != cloud.SuccessorRequested || got.State["update"] != "update-id" || len(client.tokens) != 1 || plan.State["update"] != "" {
		t.Fatalf("replay: %+v %v", got, err)
	}
	if err != nil || !got.RequestedAt.Equal(plan.RequestedAt) {
		t.Fatalf("lost persisted request time: %+v %v", got, err)
	}

}

// recordedScaleRequest keeps the inputs of UpdateNodegroupConfig.
type recordedScaleRequest struct {
	inputs  []*eks.UpdateNodegroupConfigInput
	created time.Time
}

func (r *recordedScaleRequest) UpdateNodegroupConfig(_ context.Context, in *eks.UpdateNodegroupConfigInput, _ ...func(*eks.Options)) (*eks.UpdateNodegroupConfigOutput, error) {
	r.inputs = append(r.inputs, in)
	return &eks.UpdateNodegroupConfigOutput{Update: &et.Update{Id: sdk.String("update-id"), Type: et.UpdateTypeConfigUpdate, Params: []et.UpdateParam{{Type: et.UpdateParamTypeDesiredSize, Value: sdk.String("3")}}, CreatedAt: &r.created}}, nil
}

// KubeNeuron changes only a group's size; it never changes EKS node auto
// repair or any other group setting.
func TestScaleRequestSendsOnlyTheSize(t *testing.T) {
	requested := time.Now().Add(-time.Minute)
	client := &recordedScaleRequest{created: requested}
	plan := cloud.Successor{RequestedAt: requested, Operation: "op", Phase: cloud.SuccessorPlanned, State: map[string]string{"cluster": "cluster", "before": "2", "nodegroup": "workers"}}
	for _, replay := range []bool{false, true} {
		if _, err := sendScaleRequest(t.Context(), client, "cluster", plan, replay); err != nil {
			t.Fatal(err)
		}
	}
	allowed := map[string]bool{"ClusterName": true, "NodegroupName": true, "ClientRequestToken": true, "ScalingConfig": true}
	for _, in := range client.inputs {
		if in.NodeRepairConfig != nil {
			t.Fatal("the scaling request sets nodeRepairConfig")
		}
		v := reflect.ValueOf(in).Elem()
		for i := range v.NumField() {
			if name := v.Type().Field(i).Name; !allowed[name] && v.Type().Field(i).IsExported() && !v.Field(i).IsZero() {
				t.Fatalf("the scaling request sets %s", name)
			}
		}
		if cfg := in.ScalingConfig; cfg.MinSize != nil || cfg.MaxSize != nil || sdk.ToInt32(cfg.DesiredSize) != 3 {
			t.Fatalf("scaling config %+v", cfg)
		}
	}
	if len(client.inputs) != 2 {
		t.Fatalf("requests %d", len(client.inputs))
	}
}

type scalingUpdateFixture struct {
	groupHistory
	out *eks.DescribeUpdateOutput
}

func (f scalingUpdateFixture) DescribeUpdate(_ context.Context, in *eks.DescribeUpdateInput, _ ...func(*eks.Options)) (*eks.DescribeUpdateOutput, error) {
	if sdk.ToString(in.Name) != "training" || sdk.ToString(in.NodegroupName) != "gpu" || sdk.ToString(in.UpdateId) != "update-1" {
		return nil, errors.New("unexpected EKS lookup")
	}
	return f.out, nil
}
func TestScalingUpdateComplete(t *testing.T) {
	s := cloud.Successor{Phase: cloud.SuccessorRequested, State: map[string]string{"cluster": "training", "nodegroup": "gpu", "update": "update-1"}}
	for _, tc := range []struct {
		name, id string
		status   et.UpdateStatus
		code     et.ErrorCode
		complete bool
		wantErr  error
	}{
		{"pending", "update-1", et.UpdateStatusInProgress, "", false, nil},
		{"success", "update-1", et.UpdateStatusSuccessful, "", true, nil},
		{"foreign success", "other", et.UpdateStatusSuccessful, "", false, cloud.ErrNeedsOperator},
		{"cancelled", "update-1", et.UpdateStatusCancelled, "", false, cloud.ErrNeedsOperator},
		{"capacity", "update-1", et.UpdateStatusFailed, et.ErrorCodeInsufficientFreeAddresses, false, cloud.ErrReplacementCapacity},
		{"creation failure", "update-1", et.UpdateStatusFailed, et.ErrorCodeNodeCreationFailure, false, cloud.ErrNeedsOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update := et.Update{Id: sdk.String(tc.id), Status: tc.status, Errors: []et.ErrorDetail{{ErrorCode: tc.code}}}
			p := managedProvider{repairReader: &repairReader{cluster: "training", eks: &scalingUpdateFixture{out: &eks.DescribeUpdateOutput{Update: &update}}}}
			done, err := p.scalingUpdateComplete(t.Context(), s)
			if done != tc.complete || !errors.Is(err, tc.wantErr) {
				t.Fatalf("complete=%t err=%v", done, err)
			}
		})
	}
}

// Each failed update code that counts as capacity carries its reason.
func TestScalingUpdateCapacityReason(t *testing.T) {
	s := cloud.Successor{Phase: cloud.SuccessorRequested, State: map[string]string{"cluster": "training", "nodegroup": "gpu", "update": "update-1"}}
	for code, want := range map[et.ErrorCode]capacityreason.Reason{
		et.ErrorCodeInsufficientFreeAddresses: capacityreason.NetworkAddresses,
		et.ErrorCodeIpNotAvailable:            capacityreason.NetworkAddresses,
		et.ErrorCodeEniLimitReached:           capacityreason.Unspecified,
	} {
		update := et.Update{Id: sdk.String("update-1"), Status: et.UpdateStatusFailed, Errors: []et.ErrorDetail{{ErrorCode: code}}}
		p := managedProvider{repairReader: &repairReader{cluster: "training", eks: &scalingUpdateFixture{out: &eks.DescribeUpdateOutput{Update: &update}}}}
		_, err := p.scalingUpdateComplete(t.Context(), s)
		var failure *capacityreason.Failure
		if !errors.As(err, &failure) || failure.Reason != want || !errors.Is(err, cloud.ErrReplacementCapacity) {
			t.Errorf("%s: err=%v, want reason %q", code, err, want)
		}
	}
}

func TestRecordedScalingUpdateChecksReportedTarget(t *testing.T) {
	s := cloud.Successor{Phase: cloud.SuccessorRequested, State: map[string]string{"cluster": "training", "nodegroup": "gpu", "before": "2", "update": "update-1"}}
	for _, tc := range []struct {
		param et.UpdateParamType
		value string
		valid bool
	}{
		{et.UpdateParamTypeDesiredSize, "3", true},
		{et.UpdateParamTypeDesiredSize, "4", false},
		{et.UpdateParamTypeMaxSize, "3", false},
		{et.UpdateParamTypeMinSize, "2", false},
	} {
		update := et.Update{Id: sdk.String("update-1"), Type: et.UpdateTypeConfigUpdate, Status: et.UpdateStatusSuccessful, Params: []et.UpdateParam{{Type: tc.param, Value: &tc.value}}}
		p := managedProvider{repairReader: &repairReader{cluster: "training", eks: &scalingUpdateFixture{out: &eks.DescribeUpdateOutput{Update: &update}}}}
		complete, err := p.scalingUpdateComplete(t.Context(), s)
		if complete != tc.valid || (tc.valid && err != nil) || (!tc.valid && !errors.Is(err, cloud.ErrNeedsOperator)) {
			t.Errorf("%s=%s: complete=%v err=%v", tc.param, tc.value, complete, err)
		}
	}
}
