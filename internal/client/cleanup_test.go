// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"testing"
	"testing/synctest"

	garmErrors "github.com/cloudbase/garm-provider-common/errors"
	"github.com/cloudbase/garm-provider-oci/config"
	"github.com/oracle/oci-go-sdk/v49/common"
	"github.com/oracle/oci-go-sdk/v49/core"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestMissingRunnerByName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		cfg := &config.Config{CompartmentId: "compartment"}
		compute := new(MockComputeClient)
		cli := &OciCli{cfg: cfg, computeClient: compute, controllerID: "controller"}
		compute.On("ListInstances", ctx, core.ListInstancesRequest{CompartmentId: &cfg.CompartmentId}).
			Return(core.ListInstancesResponse{}, nil)

		_, err := cli.GetInstance(ctx, "runner")
		require.ErrorIs(t, err, garmErrors.ErrNotFound)
		require.NoError(t, cli.DeleteInstance(ctx, "runner"))
	})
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
	tags := map[string]string{"Name": "runner", "GARM_CONTROLLER_ID": "controller"}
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
			synctest.Test(t, func(t *testing.T) {
				compute := new(MockComputeClient)
				cli := &OciCli{cfg: cfg, computeClient: compute, controllerID: "controller"}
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
		})
	}
}

func TestDeleteInstanceDoesNotHidePageFailure(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{CompartmentId: "compartment"}
	compute := new(MockComputeClient)
	cli := &OciCli{cfg: cfg, computeClient: compute, controllerID: "controller"}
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
	cli := &OciCli{computeClient: compute, controllerID: "controller"}
	id := "ocid1.instance.runner"
	req := core.TerminateInstanceRequest{InstanceId: &id}
	ambiguous := instanceServiceError("NotAuthorizedOrNotFound")
	get := core.GetInstanceRequest{InstanceId: &id}
	compute.On("GetInstance", ctx, get).Return(core.GetInstanceResponse{}, instanceServiceError("NotFound")).Once()
	compute.On("GetInstance", ctx, get).Return(core.GetInstanceResponse{}, ambiguous).Once()
	compute.On("GetInstance", ctx, get).Return(core.GetInstanceResponse{Instance: core.Instance{
		Id: &id, FreeformTags: map[string]string{"GARM_CONTROLLER_ID": "controller"},
	}}, nil).Twice()
	compute.On("TerminateInstance", ctx, req).Return(core.TerminateInstanceResponse{}, instanceServiceError("NotFound")).Once()
	compute.On("TerminateInstance", ctx, req).Return(core.TerminateInstanceResponse{}, ambiguous).Once()

	require.NoError(t, cli.DeleteInstance(ctx, id))
	require.ErrorIs(t, cli.DeleteInstance(ctx, id), ambiguous)
	compute.AssertNumberOfCalls(t, "TerminateInstance", 0)
	require.NoError(t, cli.DeleteInstance(ctx, id))
	require.ErrorIs(t, cli.DeleteInstance(ctx, id), ambiguous)
	compute.AssertExpectations(t)
}

func TestOCIDMutationsRequireOwnership(t *testing.T) {
	ctx := t.Context()
	id := "ocid1.instance.runner"
	for _, tc := range []struct {
		name, controller, returnedID string
		tags                         map[string]string
	}{
		{"foreign", "controller", id, map[string]string{"GARM_CONTROLLER_ID": "other"}},
		{"untagged", "controller", id, nil},
		{"unconfigured", "", id, nil},
		{"wrong instance", "controller", "ocid1.instance.other", map[string]string{"GARM_CONTROLLER_ID": "controller"}},
	} {
		for operation, mutate := range map[string]func(*OciCli, context.Context, string) error{
			"delete": (*OciCli).DeleteInstance,
			"start":  (*OciCli).StartInstance,
			"stop":   (*OciCli).StopInstance,
		} {
			t.Run(tc.name+"/"+operation, func(t *testing.T) {
				compute := new(MockComputeClient)
				cli := &OciCli{controllerID: tc.controller, computeClient: compute}
				compute.On("GetInstance", ctx, core.GetInstanceRequest{InstanceId: &id}).Return(core.GetInstanceResponse{Instance: core.Instance{
					Id: &tc.returnedID, FreeformTags: tc.tags,
				}}, nil)
				compute.On("TerminateInstance", ctx, mock.Anything).Return(core.TerminateInstanceResponse{}, nil)
				compute.On("InstanceAction", ctx, mock.Anything).Return(core.InstanceActionResponse{}, nil)

				err := mutate(cli, ctx, id)
				compute.AssertNumberOfCalls(t, "TerminateInstance", 0)
				compute.AssertNumberOfCalls(t, "InstanceAction", 0)
				require.Error(t, err)
			})
		}
	}
}

func TestDeleteAfterLostLaunchReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		compute := new(MockComputeClient)
		cli := &OciCli{controllerID: "controller", cfg: &config.Config{}, computeClient: compute}
		vm := core.Instance{Id: common.String("ocid1.instance.runner"), FreeformTags: map[string]string{"GARM_CONTROLLER_ID": "controller", "Name": "runner"}}
		compute.On("ListInstances", mock.Anything, mock.Anything).Return(core.ListInstancesResponse{}, nil).Twice()
		compute.On("ListInstances", mock.Anything, mock.Anything).Return(core.ListInstancesResponse{Items: []core.Instance{vm}}, nil).Once()
		compute.On("TerminateInstance", mock.Anything, core.TerminateInstanceRequest{InstanceId: vm.Id}).Return(core.TerminateInstanceResponse{}, nil).Once()
		require.NoError(t, cli.DeleteInstance(t.Context(), "runner"))
		compute.AssertExpectations(t)
	})
}

func TestCancelDeleteWhileWaitingForVisibility(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	compute := new(MockComputeClient)
	cli := &OciCli{controllerID: "controller", cfg: &config.Config{}, computeClient: compute}
	compute.On("ListInstances", mock.Anything, mock.Anything).Run(func(mock.Arguments) { cancel() }).Return(core.ListInstancesResponse{}, nil).Once()
	require.ErrorIs(t, cli.DeleteInstance(ctx, "runner"), context.Canceled)
}
