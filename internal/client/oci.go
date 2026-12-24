// SPDX-License-Identifier: Apache-2.0
// Copyright 2024 Cloudbase Solutions SRL
//
//    Licensed under the Apache License, Version 2.0 (the "License"); you may
//    not use this file except in compliance with the License. You may obtain
//    a copy of the License at
//
//         http://www.apache.org/licenses/LICENSE-2.0
//
//    Unless required by applicable law or agreed to in writing, software
//    distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
//    WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
//    License for the specific language governing permissions and limitations
//    under the License.

package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	garmErrors "github.com/cloudbase/garm-provider-common/errors"
	"github.com/cloudbase/garm-provider-oci/config"
	"github.com/cloudbase/garm-provider-oci/internal/spec"
	"github.com/oracle/oci-go-sdk/v49/common"
	"github.com/oracle/oci-go-sdk/v49/core"
)

func NewOciCli(ctx context.Context, cfg *config.Config, controllerID string) (*OciCli, error) {
	privateKey, err := cfg.GetPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("error getting private key: %w", err)
	}
	confProvider := common.NewRawConfigurationProvider(
		cfg.TenancyID,
		cfg.UserID,
		cfg.Region,
		cfg.Fingerprint,
		privateKey,
		common.String(cfg.PrivateKeyPassword),
	)
	computeClient, err := core.NewComputeClientWithConfigurationProvider(confProvider)
	if err != nil {
		return nil, fmt.Errorf("error creating compute client: %w", err)
	}
	return &OciCli{
		controllerID:  controllerID,
		computeClient: computeClient,
		cfg:           cfg,
	}, nil
}

type ClientInterface interface {
	LaunchInstance(ctx context.Context, request core.LaunchInstanceRequest) (core.LaunchInstanceResponse, error)
	GetInstance(ctx context.Context, request core.GetInstanceRequest) (core.GetInstanceResponse, error)
	TerminateInstance(ctx context.Context, request core.TerminateInstanceRequest) (core.TerminateInstanceResponse, error)
	ListInstances(ctx context.Context, request core.ListInstancesRequest) (core.ListInstancesResponse, error)
	InstanceAction(ctx context.Context, request core.InstanceActionRequest) (core.InstanceActionResponse, error)
}

type OciCli struct {
	controllerID  string
	cfg           *config.Config
	computeClient ClientInterface
}

func (o *OciCli) Config() *config.Config {
	return o.cfg
}

func (o *OciCli) ComputeClient() ClientInterface {
	return o.computeClient
}

func (o *OciCli) SetConfig(cfg *config.Config) {
	o.cfg = cfg
}

func (o *OciCli) SetComputeClient(computeClient ClientInterface) {
	o.computeClient = computeClient
}

func (o *OciCli) CreateInstance(ctx context.Context, spec *spec.RunnerSpec) (core.Instance, error) {
	req := core.LaunchInstanceRequest{
		LaunchInstanceDetails: core.LaunchInstanceDetails{
			CompartmentId:      &spec.CompartmentID,
			AvailabilityDomain: &spec.AvailabilityDomain,
			DisplayName:        &spec.BootstrapParams.Name,
			Shape:              &spec.BootstrapParams.Flavor,
			CreateVnicDetails: &core.CreateVnicDetails{
				SubnetId: &spec.SubnetID,
				NsgIds:   []string{spec.NsgID},
			},
			ShapeConfig: &core.LaunchInstanceShapeConfigDetails{
				Ocpus:       common.Float32(spec.Ocpus),
				MemoryInGBs: common.Float32(spec.MemoryInGBs),
			},
			FreeformTags: map[string]string{
				"Name":               spec.BootstrapParams.Name,
				"GARM_POOL_ID":       spec.BootstrapParams.PoolID,
				"OSType":             string(spec.BootstrapParams.OSType),
				"OSArch":             string(spec.BootstrapParams.OSArch),
				"GARM_CONTROLLER_ID": spec.ControllerID,
			},
			Metadata: map[string]string{
				"user_data":           spec.UserData,
				"ssh_authorized_keys": strings.Join(spec.SSHPublicKeys, "\n"),
			},
			SourceDetails: core.InstanceSourceViaImageDetails{
				ImageId:             &spec.BootstrapParams.Image,
				BootVolumeSizeInGBs: &spec.BootVolumeSize,
			},
		},
	}
	if spec.Preemptible {
		req.PreemptibleInstanceConfig = &core.PreemptibleInstanceConfigDetails{
			PreemptionAction: core.TerminatePreemptionAction{
				PreserveBootVolume: common.Bool(false),
			},
		}
	}

	// A lost reply from a later tier must not cause a new launch on the primary shape.
	if spec.FallbackShape != "" {
		const attemptTag = "GARM_ATTEMPT_ID"
		token := spec.BootstrapParams.InstanceToken
		if token == "" {
			token = spec.UserData
		}
		attemptID := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
		runnerTags := req.FreeformTags
		existing, err := o.FindInstanceByTags(ctx, runnerTags)
		if err == nil {
			if existing.FreeformTags[attemptTag] != attemptID {
				return core.Instance{}, errors.New("existing runner does not match the current bootstrap attempt")
			}
			switch existing.LifecycleState {
			case core.InstanceLifecycleStateProvisioning, core.InstanceLifecycleStateStarting, core.InstanceLifecycleStateRunning:
				return *existing, nil
			default:
				return core.Instance{}, fmt.Errorf("existing runner is in state %s", existing.LifecycleState)
			}
		}
		if !errors.Is(err, garmErrors.ErrNotFound) {
			return core.Instance{}, fmt.Errorf("checking for an existing runner: %w", err)
		}
		req.FreeformTags[attemptTag] = attemptID
	}

	instance, err := o.launch(ctx, req, spec.Preemptible)
	if spec.FallbackShape == "" || !outOfHostCapacity(err) {
		return instance, err
	}

	req.Shape = &spec.FallbackShape
	instance, err = o.launch(ctx, req, true)
	if !spec.AllowOnDemandFallback || !outOfHostCapacity(err) {
		return instance, err
	}

	req.Shape = &spec.BootstrapParams.Flavor
	req.PreemptibleInstanceConfig = nil
	return o.launch(ctx, req, true)
}

func outOfHostCapacity(err error) bool {
	var serviceErr common.ServiceError
	if !errors.As(err, &serviceErr) || serviceErr.GetHTTPStatusCode() != http.StatusInternalServerError || serviceErr.GetCode() != "InternalError" {
		return false
	}
	message := strings.TrimSpace(serviceErr.GetMessage())
	return strings.EqualFold(strings.TrimSuffix(message, "."), "Out of host capacity")
}

func (o *OciCli) launch(ctx context.Context, req core.LaunchInstanceRequest, stableToken bool) (core.Instance, error) {
	if err := ctx.Err(); err != nil {
		return core.Instance{}, err
	}
	if stableToken {
		// The SDK generates a new token per call. GARM can repeat the same launch in a new process.
		payload, err := json.Marshal(req.LaunchInstanceDetails)
		if err != nil {
			return core.Instance{}, fmt.Errorf("encoding launch details: %w", err)
		}
		req.OpcRetryToken = common.String(fmt.Sprintf("%x", sha256.Sum256(payload)))
	}
	response, err := o.computeClient.LaunchInstance(ctx, req)
	if err != nil {
		return core.Instance{}, fmt.Errorf("error creating instance: %w", err)
	}
	return response.Instance, nil
}

func (o *OciCli) resolveInstanceID(ctx context.Context, idOrName string) (string, error) {
	if strings.HasPrefix(idOrName, "ocid1.instance.") {
		return idOrName, nil
	}
	if idOrName == "" {
		return "", errors.New("instance name or ID is required")
	}
	instance, err := o.FindInstanceByTags(ctx, map[string]string{"Name": idOrName})
	if err != nil {
		return "", fmt.Errorf("failed to determine instance: %w", err)
	}
	return *instance.Id, nil
}

func (o *OciCli) GetInstance(ctx context.Context, instanceID string) (core.Instance, error) {
	id, err := o.resolveInstanceID(ctx, instanceID)
	if err != nil {
		return core.Instance{}, err
	}
	resp, err := o.computeClient.GetInstance(ctx, core.GetInstanceRequest{InstanceId: &id})
	if err != nil {
		return core.Instance{}, fmt.Errorf("error getting instance: %w", err)
	}
	if resp.Id == nil || *resp.Id == "" {
		return core.Instance{}, errors.New("OCI returned an instance without an ID")
	}
	return resp.Instance, nil
}

func (o *OciCli) requireOwnedInstance(ctx context.Context, id string) error {
	if strings.TrimSpace(o.controllerID) == "" {
		return errors.New("controller ID is required to modify an instance")
	}
	instance, err := o.GetInstance(ctx, id)
	if err != nil {
		return err
	}
	if *instance.Id != id || instance.FreeformTags["GARM_CONTROLLER_ID"] != o.controllerID {
		return errors.New("instance does not belong to this controller")
	}
	return nil
}

func instanceNotFound(err error) bool {
	// NotAuthorizedOrNotFound can also indicate missing permissions.
	var serviceErr common.ServiceError
	return errors.As(err, &serviceErr) && serviceErr.GetHTTPStatusCode() == http.StatusNotFound && serviceErr.GetCode() == "NotFound"
}

func (o *OciCli) resolveDeleteID(ctx context.Context, idOrName string) (string, error) {
	id, err := o.resolveInstanceID(ctx, idOrName)
	for _, delay := range []time.Duration{time.Second, 2 * time.Second} {
		if !errors.Is(err, garmErrors.ErrNotFound) {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(delay):
		}
		id, err = o.resolveInstanceID(ctx, idOrName)
	}
	return id, err
}

func (o *OciCli) DeleteInstance(ctx context.Context, instanceID string) error {
	if strings.TrimSpace(o.controllerID) == "" {
		return errors.New("controller ID is required to modify an instance")
	}
	id, err := o.resolveDeleteID(ctx, instanceID)
	if errors.Is(err, garmErrors.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	if strings.HasPrefix(instanceID, "ocid1.instance.") {
		err = o.requireOwnedInstance(ctx, id)
		if instanceNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	_, err = o.computeClient.TerminateInstance(ctx, core.TerminateInstanceRequest{InstanceId: &id})
	if err != nil && !instanceNotFound(err) {
		return fmt.Errorf("error terminating instance: %w", err)
	}
	return nil
}

func (o *OciCli) ListInstances(ctx context.Context, poolID string) ([]core.Instance, error) {
	return o.listInstancesByTags(ctx, map[string]string{"GARM_POOL_ID": poolID})
}

func (o *OciCli) listInstancesByTags(ctx context.Context, tags map[string]string) ([]core.Instance, error) {
	request := core.ListInstancesRequest{CompartmentId: &o.cfg.CompartmentId}
	instances := []core.Instance{}
	for {
		page, err := o.computeClient.ListInstances(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("error listing instances: %w", err)
		}
		for _, instance := range page.Items {
			if instance.LifecycleState == core.InstanceLifecycleStateTerminated || instance.LifecycleState == core.InstanceLifecycleStateTerminating {
				continue
			}
			if o.controllerID != "" && instance.FreeformTags["GARM_CONTROLLER_ID"] != o.controllerID {
				continue
			}
			if !matchesTags(instance.FreeformTags, tags) {
				continue
			}
			if instance.Id == nil || *instance.Id == "" {
				return nil, errors.New("OCI returned an instance without an ID")
			}
			instances = append(instances, instance)
		}
		if page.OpcNextPage == nil || *page.OpcNextPage == "" {
			return instances, nil
		}
		request.Page = page.OpcNextPage
	}
}

func matchesTags(actual, wanted map[string]string) bool {
	for key, value := range wanted {
		if actual[key] != value {
			return false
		}
	}
	return true
}

func (o *OciCli) FindInstanceByTags(ctx context.Context, tags map[string]string) (*core.Instance, error) {
	instances, err := o.listInstancesByTags(ctx, tags)
	if err != nil {
		return nil, err
	}
	switch len(instances) {
	case 0:
		return nil, garmErrors.ErrNotFound
	case 1:
		return &instances[0], nil
	default:
		return nil, errors.New("multiple instances match the requested tags")
	}
}

func (o *OciCli) StopInstance(ctx context.Context, instanceID string) error {
	if err := o.requireOwnedInstance(ctx, instanceID); err != nil {
		return err
	}
	req := core.InstanceActionRequest{
		Action:     core.InstanceActionActionStop,
		InstanceId: &instanceID,
	}
	_, err := o.computeClient.InstanceAction(ctx, req)
	if err != nil {
		return fmt.Errorf("error stopping instance: %w", err)
	}
	return nil
}

func (o *OciCli) StartInstance(ctx context.Context, instanceID string) error {
	if err := o.requireOwnedInstance(ctx, instanceID); err != nil {
		return err
	}
	req := core.InstanceActionRequest{
		Action:     core.InstanceActionActionStart,
		InstanceId: &instanceID,
	}
	_, err := o.computeClient.InstanceAction(ctx, req)
	if err != nil {
		return fmt.Errorf("error starting instance: %w", err)
	}
	return nil
}
