// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"testing"

	garmErrors "github.com/cloudbase/garm-provider-common/errors"
	"github.com/cloudbase/garm-provider-oci/config"
	"github.com/oracle/oci-go-sdk/v49/common"
	"github.com/oracle/oci-go-sdk/v49/core"
	"github.com/stretchr/testify/require"
)

func TestMissingRunnerByName(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{CompartmentId: "compartment"}
	compute := new(MockComputeClient)
	cli := &OciCli{cfg: cfg, computeClient: compute}
	compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId}).
		Return(core.ListInstancesResponse{}, nil)

	_, err := cli.GetInstance(ctx, "runner")
	require.ErrorIs(t, err, garmErrors.ErrNotFound)
	require.NoError(t, cli.DeleteInstance(ctx, "runner"))
}

func TestInstanceLookupAcrossPages(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{CompartmentId: "compartment"}
	compute := new(MockComputeClient)
	cli := &OciCli{cfg: cfg, computeClient: compute, controllerID: "controller"}
	runner := core.Instance{
		Id:             common.String("ocid1.instance.runner"),
		LifecycleState: core.InstanceLifecycleStateRunning,
		FreeformTags:   map[string]string{"Name": "runner", "GARM_POOL_ID": "pool", "GARM_CONTROLLER_ID": "controller"},
	}
	foreign := core.Instance{
		Id:           common.String("ocid1.instance.foreign"),
		FreeformTags: map[string]string{"Name": "runner", "GARM_POOL_ID": "pool", "GARM_CONTROLLER_ID": "another"},
	}
	other := core.Instance{
		Id:           common.String("ocid1.instance.other"),
		FreeformTags: map[string]string{"Name": "other", "GARM_CONTROLLER_ID": "controller"},
	}
	next := common.String("next")
	compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId}).
		Return(core.ListInstancesResponse{Items: []core.Instance{foreign}, OpcNextPage: next}, nil)
	compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId, Page: next}).
		Return(core.ListInstancesResponse{Items: []core.Instance{other, runner}}, nil)
	compute.On("TerminateInstance", ctx, core.TerminateInstanceRequest{InstanceId: runner.Id}).
		Return(core.TerminateInstanceResponse{}, nil).Once()

	instances, err := cli.ListInstances(ctx, "pool")
	require.NoError(t, err)
	require.Equal(t, []core.Instance{runner}, instances)
	require.NoError(t, cli.DeleteInstance(ctx, "runner"))
	compute.AssertExpectations(t)
}

func TestDeleteInstanceByNameSafety(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{CompartmentId: "compartment"}
	tags := map[string]string{"Name": "runner"}
	for _, tc := range []struct {
		name      string
		items     []core.Instance
		wantError bool
	}{
		{"terminating", []core.Instance{{FreeformTags: tags, LifecycleState: core.InstanceLifecycleStateTerminating}}, false},
		{"terminated", []core.Instance{{FreeformTags: tags, LifecycleState: core.InstanceLifecycleStateTerminated}}, false},
		{"missing ID", []core.Instance{{FreeformTags: tags}}, true},
		{"ambiguous name", []core.Instance{
			{Id: common.String("ocid1.instance.a"), FreeformTags: tags},
			{Id: common.String("ocid1.instance.b"), FreeformTags: tags},
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compute := new(MockComputeClient)
			cli := &OciCli{cfg: cfg, computeClient: compute}
			compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId}).
				Return(core.ListInstancesResponse{Items: tc.items}, nil)

			err := cli.DeleteInstance(ctx, "runner")
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			compute.AssertNumberOfCalls(t, "TerminateInstance", 0)
		})
	}
}

func TestDeleteInstanceDoesNotHidePageFailure(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{CompartmentId: "compartment"}
	compute := new(MockComputeClient)
	cli := &OciCli{cfg: cfg, computeClient: compute}
	next := common.String("next")
	compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId}).
		Return(core.ListInstancesResponse{OpcNextPage: next}, nil)
	compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId, Page: next}).
		Return(core.ListInstancesResponse{}, context.DeadlineExceeded)

	require.ErrorIs(t, cli.DeleteInstance(ctx, "runner"), context.DeadlineExceeded)
}

type instanceServiceError string

func (e instanceServiceError) Error() string           { return string(e) }
func (e instanceServiceError) GetCode() string         { return string(e) }
func (e instanceServiceError) GetHTTPStatusCode() int  { return 404 }
func (e instanceServiceError) GetMessage() string      { return string(e) }
func (e instanceServiceError) GetOpcRequestID() string { return "" }

func TestDeleteInstanceByIDErrors(t *testing.T) {
	ctx := context.Background()
	compute := new(MockComputeClient)
	cli := &OciCli{computeClient: compute}
	id := "ocid1.instance.runner"
	req := core.TerminateInstanceRequest{InstanceId: &id}
	ambiguous := instanceServiceError("NotAuthorizedOrNotFound")
	compute.On("TerminateInstance", ctx, req).Return(core.TerminateInstanceResponse{}, instanceServiceError("NotFound")).Once()
	compute.On("TerminateInstance", ctx, req).Return(core.TerminateInstanceResponse{}, ambiguous).Once()

	require.NoError(t, cli.DeleteInstance(ctx, id))
	require.ErrorIs(t, cli.DeleteInstance(ctx, id), ambiguous)
}
