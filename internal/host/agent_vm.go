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

// madeByAgentVMRecipe reports whether a VM may be started, stopped, deleted or reported
// as its own by the recipe. Both kinds carry the keep label and a run label. A VM of this
// version also carries the recipe label. The released recipe (v0.2.0) set no recipe label
// and made only Spot VMs, so a Spot VM without that label counts as well.
func madeByAgentVMRecipe(labels map[string]string, provisioningModel string) bool {
	if labels[safety.KeepLabelKey] != "true" || labels[safety.TestLabelKey] == "" {
		return false
	}
	recipe, labelled := labels[agentVMLabelKey]
	if labelled {
		return recipe == agentVMLabelValue
	}
	return provisioningModel == "SPOT"
}

// checkAgentVMCreate keeps the recipe from reporting another VM of the same name as its own.
// A VM that could not be read is passed on with its error, which says what is not known.
func (h *Host) checkAgentVMCreate(vm *ComputeInstance, recipe bool) *ComputeInstance {
	if !recipe || h.LastError() != "" || vm.StatusVal == "ERROR" {
		return vm
	}
	if !madeByAgentVMRecipe(vm.LabelsVal, vm.ProvisioningModelVal) {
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
	if !spotName.MatchString(name) || !spotZone.MatchString(zone) || (action != "start" && action != "stop" && action != "delete" && action != "make-normal" && action != "make-spot") {
		h.fail(fmt.Errorf("expected an agent VM name, zone, and start, stop, delete, make-normal or make-spot"))
		return false
	}
	vm, err := h.computeSvc.Instances.Get(h.projectID, zone, name).Do()
	if err != nil {
		h.fail(err)
		return false
	}
	provisioning := ""
	if vm.Scheduling != nil {
		provisioning = vm.Scheduling.ProvisioningModel
	}
	if vm.Id == 0 || vm.Name != name || !madeByAgentVMRecipe(vm.Labels, provisioning) {
		h.fail(fmt.Errorf("refusing %s: VM %q was not created by this recipe or has no instance ID", action, name))
		return false
	}
	id := strconv.FormatUint(vm.Id, 10)
	if action == "make-normal" || action == "make-spot" {
		return h.setAgentVMKind(zone, name, id, vm, provisioning, action)
	}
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

// setAgentVMKind changes a stopped VM of the recipe between Spot and standard in place.
// Name, disk, network and the other labels stay. The recipe label is set first: a standard
// VM is the recipe's only with it, so a change that stops half-way leaves a VM that the
// recipe still manages, and a repeat finishes it.
func (h *Host) setAgentVMKind(zone, name, id string, vm *compute.Instance, provisioning, action string) bool {
	if vm.Status != "TERMINATED" {
		h.fail(fmt.Errorf("VM %q is %s; stop it before changing its kind", name, vm.Status))
		return false
	}
	if vm.Labels[agentVMLabelKey] != agentVMLabelValue {
		labels := map[string]string{agentVMLabelKey: agentVMLabelValue}
		for key, value := range vm.Labels {
			labels[key] = value
		}
		if !h.mutateComputeInstance("label", zone, name, func(ctx context.Context, requestID string) (*compute.Operation, error) {
			return h.computeSvc.Instances.SetLabels(h.projectID, zone, id, &compute.InstancesSetLabelsRequest{
				Labels: labels, LabelFingerprint: vm.LabelFingerprint,
			}).RequestId(requestID).Context(ctx).Do()
		}) {
			return false
		}
	}
	scheduling := &compute.Scheduling{
		ProvisioningModel: "STANDARD", AutomaticRestart: new(true), OnHostMaintenance: "MIGRATE",
		ForceSendFields: []string{"Preemptible"}, NullFields: []string{"InstanceTerminationAction"},
	}
	if action == "make-spot" {
		scheduling = &compute.Scheduling{
			ProvisioningModel: "SPOT", Preemptible: true, InstanceTerminationAction: "STOP",
			AutomaticRestart: new(false), OnHostMaintenance: "TERMINATE",
		}
	}
	if provisioning == scheduling.ProvisioningModel {
		h.clearErr()
		return true
	}
	return h.mutateComputeInstance(action, zone, name, func(ctx context.Context, requestID string) (*compute.Operation, error) {
		return h.computeSvc.Instances.SetScheduling(h.projectID, zone, id, scheduling).RequestId(requestID).Context(ctx).Do()
	})
}

// ComputeAgentVMSetStartup replaces the startup script of a VM of the recipe and leaves
// every other metadata item as it is. The script runs at the next boot.
func (h *Host) ComputeAgentVMSetStartup(zone, name, startup string) bool {
	if zone == "" {
		zone = h.zone
	}
	switch {
	case !spotName.MatchString(name) || !spotZone.MatchString(zone):
		h.fail(fmt.Errorf("expected an agent VM name and zone"))
		return false
	case startup == "" || len(startup) > 256*1024:
		h.fail(fmt.Errorf("the startup script must not be empty and must not exceed 256 KiB"))
		return false
	case safety.RedactSecrets(startup) != startup || spotSecretToken.MatchString(startup) || spotLiteralSecret(startup):
		h.fail(fmt.Errorf("the startup script contains a recognized secret"))
		return false
	}
	vm, err := h.computeSvc.Instances.Get(h.projectID, zone, name).Do()
	if err != nil {
		h.fail(err)
		return false
	}
	provisioning := ""
	if vm.Scheduling != nil {
		provisioning = vm.Scheduling.ProvisioningModel
	}
	if vm.Id == 0 || vm.Name != name || vm.Metadata == nil || !madeByAgentVMRecipe(vm.Labels, provisioning) {
		h.fail(fmt.Errorf("refusing startup: VM %q was not created by this recipe or has no instance ID", name))
		return false
	}
	metadata := &compute.Metadata{Fingerprint: vm.Metadata.Fingerprint}
	found := false
	for _, item := range vm.Metadata.Items {
		if item.Key == "startup-script" {
			if item.Value != nil && *item.Value == startup {
				h.clearErr()
				return true
			}
			item, found = &compute.MetadataItems{Key: item.Key, Value: new(startup)}, true
		}
		metadata.Items = append(metadata.Items, item)
	}
	if !found {
		metadata.Items = append(metadata.Items, &compute.MetadataItems{Key: "startup-script", Value: new(startup)})
	}
	id := strconv.FormatUint(vm.Id, 10)
	return h.mutateComputeInstance("startup", zone, name, func(ctx context.Context, requestID string) (*compute.Operation, error) {
		return h.computeSvc.Instances.SetMetadata(h.projectID, zone, id, metadata).RequestId(requestID).Context(ctx).Do()
	})
}
