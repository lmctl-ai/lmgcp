// SPDX-License-Identifier: MIT

package host

import (
	"strconv"
	"strings"
	"testing"

	"github.com/lmctl-ai/lmgcp/internal/safety"
)

func TestAgentVMLifecycleInFake(t *testing.T) {
	for _, test := range []struct{ kind, provisioning string }{{"spot", "SPOT"}, {"normal", "STANDARD"}} {
		t.Run(test.kind, func(t *testing.T) {
			server := spotTestServer(t)
			creator := spotTestHost(t, server, false)
			later := spotTestHost(t, server, false)
			const name = "lmgcp-recipe-fixture"
			create := func() *ComputeInstance {
				return creator.ComputeCreateAgentVM(testSpotZone, name, "e2-standard-2", testSpotImage, 30, "worker", spotTestPublicKey(t), "#!/bin/sh\necho ready\n", test.kind, "staging-vpc", "staging-app-subnet", "purpose=fixture,stage=verify")
			}
			if vm := create(); creator.LastError() != "" || vm.ProvisioningModelVal != test.provisioning || vm.StatusVal != "RUNNING" || vm.LabelsVal["purpose"] != "fixture" || vm.LabelsVal["stage"] != "verify" || vm.LabelsVal[safety.KeepLabelKey] != "true" {
				t.Fatalf("create: %#v (%s)", vm, creator.LastError())
			}
			get := func(ref string) uint64 {
				t.Helper()
				instance, err := creator.computeSvc.Instances.Get(creator.projectID, testSpotZone, ref).Do()
				if err != nil {
					t.Fatal(err)
				}
				nic := instance.NetworkInterfaces[0]
				if instance.Id == 0 || nic.Network != "global/networks/staging-vpc" || nic.Subnetwork != "regions/us-central1/subnetworks/staging-app-subnet" || len(instance.ServiceAccounts) != 0 {
					t.Fatalf("unexpected instance or interface: %v %v", instance.Id, nic)
				}
				if test.kind == "normal" && instance.Scheduling.InstanceTerminationAction != "" {
					t.Fatal("standard VM got spot scheduling")
				}
				return instance.Id
			}
			id := get(name)
			if vm := create(); creator.LastError() != "" || vm.StatusVal != "RUNNING" || get(strconv.FormatUint(id, 10)) != id {
				t.Fatalf("repeated create did not reuse the VM: %#v (%s)", vm, creator.LastError())
			}
			for _, action := range []struct{ verb, status string }{{"stop", "TERMINATED"}, {"start", "RUNNING"}} {
				if !later.ComputeAgentVMAction(testSpotZone, name, action.verb) {
					t.Fatalf("%s: %s", action.verb, later.LastError())
				}
				if vm := later.ComputeGetInstance(testSpotZone, name); vm.StatusVal != action.status {
					t.Fatalf("after %s: %#v", action.verb, vm)
				}
			}
			if !later.ComputeAgentVMAction(testSpotZone, name, "delete") {
				t.Fatal(later.LastError())
			}
			if vm := later.existingComputeInstance(testSpotZone, name); vm != nil {
				t.Fatalf("VM still exists: %#v", vm)
			}
			if disks := later.ComputeListDisks(testSpotZone); strings.Contains(strings.Join(disks, "\n"), name+"-boot") {
				t.Fatal("boot disk still exists")
			}
		})
	}
}

func TestAgentVMDoesNotAdoptAnotherKeptInstance(t *testing.T) {
	server := spotTestServer(t)
	creator := spotTestHost(t, server, false)
	later := spotTestHost(t, server, false)
	foreign := createTestSpotVM(t, creator)
	if creator.LastError() != "" {
		t.Fatal(creator.LastError())
	}
	// Even this run's general label editor cannot add the recipe's internal marker.
	if !creator.ComputeSetInstanceLabels(testSpotZone, foreign.NameVal, map[string]string{agentVMLabelKey: agentVMLabelValue}) {
		t.Fatal(creator.LastError())
	}
	for _, actor := range []*Host{creator, later} {
		for _, action := range []string{"start", "stop", "delete"} {
			if actor.ComputeAgentVMAction(testSpotZone, foreign.NameVal, action) || !strings.Contains(actor.LastError(), "not created by this recipe") {
				t.Fatalf("accepted %s of an unrelated retained VM: %s", action, actor.LastError())
			}
		}
	}
	vm := later.ComputeCreateAgentVM(testSpotZone, foreign.NameVal, "e2-standard-2", testSpotImage, 30, "worker", spotTestPublicKey(t), "#!/bin/sh\ntrue\n", "normal", "default", "", "")
	if vm.StatusVal != "ERROR" || !strings.Contains(later.LastError(), "not created by this recipe") {
		t.Fatalf("adopted foreign VM: %#v", vm)
	}
	if vm := later.ComputeGetInstance(testSpotZone, foreign.NameVal); vm.StatusVal != "RUNNING" || vm.ProvisioningModelVal != "SPOT" {
		t.Fatalf("foreign VM changed: %#v", vm)
	}
}

func TestAgentVMValidatesNetworkAndReservedLabels(t *testing.T) {
	h := spotTestHost(t, spotTestServer(t), false)
	for _, test := range []struct{ network, subnet, labels, want string }{
		{"staging-vpc", "", "", "requires a subnet"},
		{"staging-vpc", "prod-app-subnet", "", "must belong"},
		{"bad/name", "", "", "resource names"},
		{"default", "", "lmgcp_recipe=agent-vm", "reserved"},
	} {
		vm := h.ComputeCreateAgentVM(testSpotZone, "lmgcp-invalid-fixture", "e2-medium", testSpotImage, 20, "worker", spotTestPublicKey(t), "#!/bin/sh\ntrue\n", "normal", test.network, test.subnet, test.labels)
		if vm.StatusVal != "ERROR" || !strings.Contains(h.LastError(), test.want) {
			t.Errorf("accepted %+v: %#v (%s)", test, vm, h.LastError())
		}
	}
	if vm := h.existingComputeInstance(testSpotZone, "lmgcp-invalid-fixture"); vm != nil {
		t.Fatalf("invalid input created a VM: %#v", vm)
	}
}
