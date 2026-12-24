// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/cloudbase/garm-provider-oci/config"
	"github.com/cloudbase/garm-provider-oci/internal/spec"
	"github.com/oracle/oci-go-sdk/v49/common"
	"github.com/oracle/oci-go-sdk/v49/core"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func testBootstrap(extra string) params.BootstrapInstance {
	return params.BootstrapInstance{
		Name:   "runner",
		Flavor: "VM.Standard.E6.Flex",
		Image:  "image",
		OSType: params.Linux,
		OSArch: params.Amd64,
		Tools: []params.RunnerApplicationDownload{{
			OS: common.String("linux"), Architecture: common.String("amd64"),
			DownloadURL: common.String("MockURL"), Filename: common.String("garm-runner"),
		}},
		ExtraSpecs: json.RawMessage(extra),
	}
}

func TestCreateInstancePreemptible(t *testing.T) {
	for _, tt := range []struct {
		name        string
		extraSpecs  string
		preemptible bool
		launchErr   error
	}{
		{"omitted", `{}`, false, nil},
		{"disabled", `{"preemptible":false}`, false, nil},
		{"enabled", `{"preemptible":true}`, true, nil},
		{"no fallback on rejection", `{"preemptible":true}`, true, errors.New("preemptible launch rejected")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner, err := spec.GetRunnerSpecFromBootstrapParams(&config.Config{}, testBootstrap(tt.extraSpecs), "controller")
			require.NoError(t, err)

			compute := new(MockComputeClient)
			compute.On("LaunchInstance", t.Context(), mock.Anything).Return(core.LaunchInstanceResponse{}, tt.launchErr).Once()
			cli := &OciCli{computeClient: compute}
			_, err = cli.CreateInstance(t.Context(), runner)
			require.ErrorIs(t, err, tt.launchErr)
			require.Len(t, compute.Calls, 1)

			req := compute.Calls[0].Arguments.Get(1).(core.LaunchInstanceRequest)
			request, err := req.HTTPRequest(http.MethodPost, "/instances", nil, nil)
			require.NoError(t, err)
			defer request.Body.Close()
			var body map[string]json.RawMessage
			require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
			if tt.preemptible {
				require.JSONEq(t, `{"preemptionAction":{"type":"TERMINATE","preserveBootVolume":false}}`, string(body["preemptibleInstanceConfig"]))
			} else {
				require.Nil(t, req.PreemptibleInstanceConfig)
				require.NotContains(t, body, "preemptibleInstanceConfig")
			}
		})
	}
}

func TestPreemptibleLaunchRetryToken(t *testing.T) {
	compute := new(MockComputeClient)
	compute.On("LaunchInstance", t.Context(), mock.Anything).Return(core.LaunchInstanceResponse{}, context.DeadlineExceeded).Times(3)
	cli := &OciCli{computeClient: compute}
	launch := func(name string) string {
		_, err := cli.CreateInstance(t.Context(), &spec.RunnerSpec{
			Preemptible:     true,
			BootstrapParams: params.BootstrapInstance{Name: name, PoolID: "pool"},
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		req := compute.Calls[len(compute.Calls)-1].Arguments.Get(1).(core.LaunchInstanceRequest)
		require.NotEmpty(t, req.OpcRetryToken)
		return *req.OpcRetryToken
	}

	first := launch("runner-1")
	require.Equal(t, first, launch("runner-1"))
	require.NotEqual(t, first, launch("runner-2"))
	compute.AssertExpectations(t)
}
func TestInvalidFallback(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
	}{
		{"same shape", `{"preemptible":true,"fallback_shape":"VM.Standard.E6.Flex"}`},
		{"cross architecture", `{"preemptible":true,"fallback_shape":"VM.Standard.A1.Flex"}`},
		{"unknown shape", `{"preemptible":true,"fallback_shape":"invalid"}`},
		{"on demand pool", `{"fallback_shape":"VM.Standard.E5.Flex"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := spec.GetRunnerSpecFromBootstrapParams(&config.Config{}, testBootstrap(tc.extra), "controller")
			require.ErrorContains(t, err, "fallback_shape requires")
		})
	}
}

type launchError struct {
	status        int
	code, message string
}

func (e launchError) Error() string           { return e.message }
func (e launchError) GetHTTPStatusCode() int  { return e.status }
func (e launchError) GetCode() string         { return e.code }
func (e launchError) GetMessage() string      { return e.message }
func (e launchError) GetOpcRequestID() string { return "request" }

func TestCapacityPolicy(t *testing.T) {
	const base = `
availability_domain = "ad"
compartment_id = "compartment"
subnet_id = "subnet"
network_security_group_id = "nsg"
tenancy_id = "tenancy"
user_id = "user"
region = "region"
fingerprint = "fingerprint"
private_key_path = "key"
`
	const enabled = "allow_on_demand = true"
	const disabled = "allow_on_demand = false"
	example, err := os.ReadFile(filepath.Join("..", "..", "examples", "e6-e5.json"))
	require.NoError(t, err)
	both := string(example)
	full := launchError{500, "InternalError", "Out of host capacity."}
	for _, tc := range []struct {
		name, policy, extra string
		results             []error
	}{
		{"enabled direct", enabled, `{}`, []error{nil}},
		{"blocked implicit", disabled, `{}`, nil},
		{"blocked explicit", disabled, `{"preemptible":false}`, nil},
		{"single spot only", enabled, `{"preemptible":true}`, []error{full}},
		{"first available", enabled, both, []error{nil}},
		{"second available", disabled, both, []error{full, nil}},
		{"disabled stops after spot", disabled, both, []error{full, full}},
		{"third available", enabled, both, []error{full, full, nil}},
		{"third failure stops", enabled, both, []error{full, full, full}},
		{"first timeout", enabled, both, []error{context.DeadlineExceeded}},
		{"second timeout", enabled, both, []error{full, context.DeadlineExceeded}},
		{"generic error", enabled, both, []error{launchError{500, "InternalError", "Internal server error"}}},
		{"permission failure", enabled, both, []error{launchError{403, "NotAuthorized", "Out of host capacity"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "provider.toml")
			require.NoError(t, os.WriteFile(path, []byte(base+tc.policy), 0600))
			cfg, err := config.NewConfig(path)
			require.NoError(t, err)
			data := testBootstrap(tc.extra)
			runner, err := spec.GetRunnerSpecFromBootstrapParams(cfg, data, "controller")
			if tc.results == nil {
				require.ErrorContains(t, err, "on-demand launches are disabled")
				require.Nil(t, runner)
				return
			}
			require.NoError(t, err)
			compute := new(MockComputeClient)
			if runner.FallbackShape != "" {
				compute.On("ListInstances", t.Context(), mock.Anything).Return(core.ListInstancesResponse{}, nil).Once()
			}
			for _, result := range tc.results {
				compute.On("LaunchInstance", t.Context(), mock.Anything).Return(core.LaunchInstanceResponse{}, result).Once()
			}
			cli := &OciCli{cfg: cfg, computeClient: compute}
			_, err = cli.CreateInstance(t.Context(), runner)
			require.ErrorIs(t, err, tc.results[len(tc.results)-1])
			compute.AssertNumberOfCalls(t, "LaunchInstance", len(tc.results))
			compute.AssertExpectations(t)
			tokens := map[string]bool{}
			i := 0
			for _, call := range compute.Calls {
				if call.Method != "LaunchInstance" {
					continue
				}
				req := call.Arguments.Get(1).(core.LaunchInstanceRequest)
				require.Equal(t, []string{"VM.Standard.E6.Flex", "VM.Standard.E5.Flex", "VM.Standard.E6.Flex"}[i], *req.Shape)
				require.Equal(t, runner.Preemptible && i < 2, req.PreemptibleInstanceConfig != nil)
				require.Equal(t, data.Image, *req.SourceDetails.(core.InstanceSourceViaImageDetails).ImageId)
				if runner.Preemptible {
					require.NotEmpty(t, req.OpcRetryToken)
					require.False(t, tokens[*req.OpcRetryToken])
					tokens[*req.OpcRetryToken] = true
				}
				i++
			}
		})
	}
}

func TestFallbackRecoversLostLaunchResponse(t *testing.T) {
	cfg := &config.Config{CompartmentId: "compartment", AllowOnDemand: common.Bool(true)}
	data := testBootstrap(`{"preemptible":true,"fallback_shape":"VM.Standard.E5.Flex"}`)
	data.PoolID = "pool"
	data.InstanceToken = "same-attempt"
	runner, err := spec.GetRunnerSpecFromBootstrapParams(cfg, data, "controller")
	require.NoError(t, err)
	full := launchError{500, "InternalError", "Out of host capacity"}
	for _, tier := range []int{2, 3} {
		t.Run(fmt.Sprintf("tier-%d", tier), func(t *testing.T) {
			compute := new(MockComputeClient)
			cli := &OciCli{cfg: cfg, controllerID: "controller", computeClient: compute}
			compute.On("ListInstances", t.Context(), mock.Anything).Return(core.ListInstancesResponse{}, nil).Once()
			compute.On("LaunchInstance", t.Context(), mock.Anything).Return(core.LaunchInstanceResponse{}, full).Times(tier - 1)
			var existing core.Instance
			compute.On("LaunchInstance", t.Context(), mock.Anything).Run(func(args mock.Arguments) {
				req := args.Get(1).(core.LaunchInstanceRequest)
				existing = core.Instance{Id: common.String("ocid1.instance.existing"), FreeformTags: req.FreeformTags, Shape: req.Shape, LifecycleState: core.InstanceLifecycleStateProvisioning}
			}).Return(core.LaunchInstanceResponse{}, context.DeadlineExceeded).Once()
			_, err := cli.CreateInstance(t.Context(), runner)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotContains(t, fmt.Sprint(existing.FreeformTags), data.InstanceToken)
			compute.On("ListInstances", t.Context(), mock.Anything).Return(core.ListInstancesResponse{Items: []core.Instance{existing}}, nil).Once()
			compute.On("LaunchInstance", t.Context(), mock.Anything).Return(core.LaunchInstanceResponse{}, errors.New("duplicate launch")).Maybe()
			recovered, err := cli.CreateInstance(t.Context(), runner)
			require.NoError(t, err)
			require.Equal(t, existing, recovered)
			compute.AssertNumberOfCalls(t, "LaunchInstance", tier)
		})
	}
}

func TestFallbackRejectsStaleRunner(t *testing.T) {
	for _, tc := range []struct {
		name, firstToken, nextToken string
		missingTag                  bool
	}{
		{"new token", "first-token", "next-token", false},
		{"no token", "", "", false},
		{"missing tag", "first-token", "first-token", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{CompartmentId: "compartment"}
			data := testBootstrap(`{"preemptible":true,"fallback_shape":"VM.Standard.E5.Flex"}`)
			data.InstanceToken = tc.firstToken
			runner, err := spec.GetRunnerSpecFromBootstrapParams(cfg, data, "controller")
			require.NoError(t, err)
			compute := new(MockComputeClient)
			cli := &OciCli{cfg: cfg, controllerID: "controller", computeClient: compute}
			compute.On("ListInstances", t.Context(), mock.Anything).Return(core.ListInstancesResponse{}, nil).Once()
			compute.On("LaunchInstance", t.Context(), mock.Anything).Return(core.LaunchInstanceResponse{}, context.DeadlineExceeded).Once()
			_, err = cli.CreateInstance(t.Context(), runner)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			tags := compute.Calls[1].Arguments.Get(1).(core.LaunchInstanceRequest).FreeformTags
			if tc.firstToken == "" {
				runner.UserData = "different-user-data"
			}
			if tc.missingTag {
				delete(tags, "GARM_ATTEMPT_ID")
			}
			runner.BootstrapParams.InstanceToken = tc.nextToken
			existing := core.Instance{Id: common.String("ocid1.instance.old"), FreeformTags: tags, LifecycleState: core.InstanceLifecycleStateRunning}
			compute.On("ListInstances", t.Context(), mock.Anything).Return(core.ListInstancesResponse{Items: []core.Instance{existing}}, nil).Once()
			got, err := cli.CreateInstance(t.Context(), runner)
			require.Error(t, err)
			require.Nil(t, got.Id)
			compute.AssertNumberOfCalls(t, "LaunchInstance", 1)
		})
	}
}

func TestFallbackStopsOnLookupError(t *testing.T) {
	compute := new(MockComputeClient)
	cli := &OciCli{cfg: &config.Config{}, computeClient: compute}
	compute.On("ListInstances", t.Context(), mock.Anything).Return(core.ListInstancesResponse{}, context.DeadlineExceeded).Once()
	_, err := cli.CreateInstance(t.Context(), &spec.RunnerSpec{Preemptible: true, FallbackShape: "VM.Standard.E5.Flex", AllowOnDemandFallback: true})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	compute.AssertNumberOfCalls(t, "LaunchInstance", 0)
}
