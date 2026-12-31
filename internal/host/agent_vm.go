// SPDX-License-Identifier: MIT

package host

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/lmctl-ai/lmgcp/internal/safety"
	"google.golang.org/api/compute/v1"
)

const (
	agentVMLabelKey   = "lmgcp_recipe"
	agentVMLabelValue = "agent-vm"
)

var (
	gceName     = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	gceLabelKey = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	gceLabelVal = regexp.MustCompile(`^[a-z0-9_-]{0,63}$`)
	// Approximate USD/hour for standard VMs in us-central1.
	standardHourlyUSD = map[string]float64{"e2-medium": 0.0335, "e2-standard-2": 0.067, "e2-standard-4": 0.134}
)

func (h *Host) ComputeCreateAgentVM(zone, name, machine, image string, diskGB int64, user, key, startup, kind, network, subnet, rawLabels string) *ComputeInstance {
	if zone == "" {
		zone = h.zone
	}
	if network == "" {
		network = "default"
	}
	var err error
	labels := map[string]string{}
	switch {
	case kind != "spot" && kind != "normal":
		err = fmt.Errorf("VM kind must be spot or normal")
	case !gceName.MatchString(network) || subnet != "" && !gceName.MatchString(subnet):
		err = fmt.Errorf("network and subnet must be resource names, not URLs")
	}
	if err == nil && rawLabels != "" {
		for _, pair := range strings.Split(rawLabels, ",") {
			label, value, found := strings.Cut(pair, "=")
			if _, duplicate := labels[label]; !found || duplicate || strings.HasPrefix(label, "lmgcp_") || !gceLabelKey.MatchString(label) || !gceLabelVal.MatchString(value) || safety.RedactSecrets(value) != value || spotSecretToken.MatchString(value) {
				err = fmt.Errorf("labels must be unique comma-separated key=value pairs; lmgcp_ keys are reserved and secrets are not allowed")
				break
			}
			labels[label] = value
		}
		if len(labels) > 60 {
			err = fmt.Errorf("at most 60 user labels are allowed")
		}
	}
	if err != nil {
		h.fail(err)
		return failedComputeInstance(zone, name)
	}
	return h.createRetainedVM(zone, name, machine, image, diskGB, user, key, startup, kind, network, subnet, labels, true)
}

func (h *Host) agentVMNetwork(zone, network, subnet string) (string, error) {
	if network != "default" || subnet != "" {
		vpc, err := h.computeSvc.Networks.Get(h.projectID, network).Do()
		if err != nil {
			return "", fmt.Errorf("look up network: %w", err)
		}
		if subnet == "" && !vpc.AutoCreateSubnetworks {
			return "", fmt.Errorf("this network requires a subnet name")
		}
	}
	if subnet == "" {
		return "", nil
	}
	region := zone[:strings.LastIndexByte(zone, '-')]
	sn, err := h.computeSvc.Subnetworks.Get(h.projectID, region, subnet).Do()
	if err != nil {
		return "", fmt.Errorf("look up subnet in %s: %w", region, err)
	}
	want := "/projects/" + h.projectID + "/global/networks/" + network
	if !strings.HasSuffix(sn.Network, want) && sn.Network != strings.TrimPrefix(want, "/") && (h.liveMode || sn.Network != network) {
		return "", fmt.Errorf("the subnet must belong to the named network in this project")
	}
	return "regions/" + region + "/subnetworks/" + subnet, nil
}

func (h *Host) checkAgentVMCreate(vm *ComputeInstance, recipe bool) *ComputeInstance {
	if recipe && vm.StatusVal != "ERROR" && vm.LabelsVal[agentVMLabelKey] != agentVMLabelValue {
		h.fail(fmt.Errorf("VM %q already exists but was not created by this recipe", vm.NameVal))
		return failedComputeInstance(vm.ZoneVal, vm.NameVal)
	}
	return vm
}

// ComputeAgentVMAction never falls back to mutating a VM by name. The immutable ID
// binds the action to the VM whose recipe marker was checked, even after name reuse.
func (h *Host) ComputeAgentVMAction(zone, name, action string) bool {
	if zone == "" {
		zone = h.zone
	}
	if !spotName.MatchString(name) || !spotZone.MatchString(zone) || (action != "start" && action != "stop" && action != "delete") {
		h.fail(fmt.Errorf("expected an agent VM name, zone, and start, stop or delete"))
		return false
	}
	vm, err := h.computeSvc.Instances.Get(h.projectID, zone, name).Do()
	if err != nil {
		h.fail(err)
		return false
	}
	if vm.Id == 0 || vm.Name != name || vm.Labels[agentVMLabelKey] != agentVMLabelValue || vm.Labels[safety.KeepLabelKey] != "true" || vm.Labels[safety.TestLabelKey] == "" {
		h.fail(fmt.Errorf("refusing %s: VM %q was not created by this recipe or has no instance ID", action, name))
		return false
	}
	id := strconv.FormatUint(vm.Id, 10)
	ok := h.mutateComputeInstance(action, zone, name, func(ctx context.Context, requestID string) (*compute.Operation, error) {
		switch action {
		case "start":
			return h.computeSvc.Instances.Start(h.projectID, zone, id).RequestId(requestID).Context(ctx).Do()
		case "stop":
			return h.computeSvc.Instances.Stop(h.projectID, zone, id).RequestId(requestID).Context(ctx).Do()
		default:
			return h.computeSvc.Instances.Delete(h.projectID, zone, id).RequestId(requestID).Context(ctx).Do()
		}
	})
	if ok && action == "delete" {
		h.ledger.Remove("compute_instance", zone, name)
	}
	return ok
}
