// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/cloudbase/garm-provider-oci/config"
	"github.com/cloudbase/garm-provider-oci/internal/spec"
	"github.com/oracle/oci-go-sdk/v49/common"
	"github.com/oracle/oci-go-sdk/v49/core"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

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
			runner, err := spec.GetRunnerSpecFromBootstrapParams(&config.Config{}, params.BootstrapInstance{
				OSType: params.Linux,
				OSArch: "amd64",
				Tools: []params.RunnerApplicationDownload{{
					OS:           common.String("linux"),
					Architecture: common.String("amd64"),
					DownloadURL:  common.String("MockURL"),
					Filename:     common.String("garm-runner"),
				}},
				ExtraSpecs: json.RawMessage(tt.extraSpecs),
			}, "controller")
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
