// SPDX-License-Identifier: MIT

package host

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/lmctl-ai/lmgcp/internal/safety"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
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

// The released recipe (v0.2.0) made its VM with compute_create_spot_vm: Spot, the keep
// label and a run label, no recipe label. Such a VM stays manageable by the recipe.
func TestAgentVMManagesVMOfReleasedRecipe(t *testing.T) {
	server := spotTestServer(t)
	creator := spotTestHost(t, server, false)
	later := spotTestHost(t, server, false)
	old := createTestSpotVM(t, creator)
	if creator.LastError() != "" {
		t.Fatal(creator.LastError())
	}
	// The general label editor cannot add the recipe's own label.
	if !creator.ComputeSetInstanceLabels(testSpotZone, old.NameVal, map[string]string{agentVMLabelKey: agentVMLabelValue}) {
		t.Fatal(creator.LastError())
	}
	labels := later.ComputeGetInstance(testSpotZone, old.NameVal).LabelsVal
	if _, labelled := labels[agentVMLabelKey]; labelled || labels[safety.KeepLabelKey] != "true" || labels[safety.TestLabelKey] == "" {
		t.Fatalf("not the labels of the released recipe: %v", labels)
	}
	id := func() uint64 {
		t.Helper()
		instance, err := later.computeSvc.Instances.Get(later.projectID, testSpotZone, old.NameVal).Do()
		if err != nil {
			t.Fatal(err)
		}
		return instance.Id
	}
	before := id()
	// A create with the same name reports the VM and changes nothing, whatever kind is asked for.
	for _, kind := range []string{"spot", "normal"} {
		vm := later.ComputeCreateAgentVM(testSpotZone, old.NameVal, "e2-standard-2", testSpotImage, 30, "worker", spotTestPublicKey(t), "#!/bin/sh\ntrue\n", kind, "default", "", "purpose=other")
		if later.LastError() != "" || vm.StatusVal != "RUNNING" || vm.ProvisioningModelVal != "SPOT" || vm.MachineTypeVal != old.MachineTypeVal || vm.LabelsVal["purpose"] != "" || id() != before {
			t.Fatalf("create %s did not report the existing VM unchanged: %#v (%s)", kind, vm, later.LastError())
		}
	}
	for _, action := range []struct{ verb, status string }{{"stop", "TERMINATED"}, {"start", "RUNNING"}} {
		if !later.ComputeAgentVMAction(testSpotZone, old.NameVal, action.verb) {
			t.Fatalf("%s: %s", action.verb, later.LastError())
		}
		if vm := later.ComputeGetInstance(testSpotZone, old.NameVal); vm.StatusVal != action.status || id() != before {
			t.Fatalf("after %s: %#v", action.verb, vm)
		}
	}
	if !later.ComputeAgentVMAction(testSpotZone, old.NameVal, "delete") {
		t.Fatal(later.LastError())
	}
	if vm := later.existingComputeInstance(testSpotZone, old.NameVal); vm != nil {
		t.Fatalf("VM still exists: %#v", vm)
	}
}

func TestAgentVMNeverActsOnForeignVM(t *testing.T) {
	spot := &compute.Scheduling{ProvisioningModel: "SPOT", InstanceTerminationAction: "STOP"}
	standard := &compute.Scheduling{ProvisioningModel: "STANDARD"}
	both := func(more ...string) map[string]string {
		labels := map[string]string{safety.KeepLabelKey: "true", safety.TestLabelKey: "run-of-someone-else"}
		for i := 0; i+1 < len(more); i += 2 {
			labels[more[i]] = more[i+1]
		}
		return labels
	}
	for _, test := range []struct {
		name       string
		labels     map[string]string
		scheduling *compute.Scheduling
	}{
		{"no labels", nil, spot},
		{"keep label only", map[string]string{safety.KeepLabelKey: "true"}, spot},
		{"run label only", map[string]string{safety.TestLabelKey: "run-of-someone-else"}, spot},
		{"keep label not true", map[string]string{safety.KeepLabelKey: "yes", safety.TestLabelKey: "run-of-someone-else"}, spot},
		{"both labels on a standard VM", both(), standard},
		{"both labels without scheduling", both(), nil},
		{"both labels and another recipe", both(agentVMLabelKey, "other"), spot},
		{"both labels and an empty recipe label", both(agentVMLabelKey, ""), spot},
		{"the recipe label alone", map[string]string{agentVMLabelKey: agentVMLabelValue}, standard},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := spotTestServer(t)
			first := spotTestHost(t, server, false)
			later := spotTestHost(t, server, false)
			const name = "lmgcp-foreign-fixture"
			op, err := first.computeSvc.Instances.Insert(first.projectID, testSpotZone, &compute.Instance{
				Name: name, MachineType: "zones/" + testSpotZone + "/machineTypes/e2-medium", Labels: test.labels, Scheduling: test.scheduling,
			}).Do()
			if err == nil {
				_, err = first.waitComputeOperation(context.Background(), testSpotZone, op)
			}
			if err != nil {
				t.Fatal(err)
			}
			get := func() *compute.Instance {
				t.Helper()
				instance, err := first.computeSvc.Instances.Get(first.projectID, testSpotZone, name).Do()
				if err != nil {
					t.Fatal(err)
				}
				return instance
			}
			before := get()
			if before.Id == 0 || before.Status != "RUNNING" {
				t.Fatalf("fixture: %#v", before)
			}
			for _, actor := range []*Host{first, later} {
				for _, action := range []string{"start", "stop", "delete", "make-normal", "make-spot"} {
					if actor.ComputeAgentVMAction(testSpotZone, name, action) || !strings.Contains(actor.LastError(), "not created by this recipe") {
						t.Fatalf("accepted %s of a foreign VM: %s", action, actor.LastError())
					}
				}
				if actor.ComputeAgentVMSetStartup(testSpotZone, name, "#!/bin/sh\necho other\n") || !strings.Contains(actor.LastError(), "not created by this recipe") {
					t.Fatalf("accepted a startup script for a foreign VM: %s", actor.LastError())
				}
				for _, kind := range []string{"spot", "normal"} {
					vm := actor.ComputeCreateAgentVM(testSpotZone, name, "e2-standard-2", testSpotImage, 30, "worker", spotTestPublicKey(t), "#!/bin/sh\ntrue\n", kind, "default", "", "")
					if vm.StatusVal != "ERROR" || !strings.Contains(actor.LastError(), "not created by this recipe") {
						t.Fatalf("create %s reported a foreign VM as its own: %#v (%s)", kind, vm, actor.LastError())
					}
				}
			}
			after := get()
			if after.Id != before.Id || after.Status != "RUNNING" || len(after.Labels) != len(test.labels) || after.Metadata != nil ||
				(after.Scheduling == nil) != (test.scheduling == nil) || after.Scheduling != nil && after.Scheduling.ProvisioningModel != test.scheduling.ProvisioningModel {
				t.Fatalf("foreign VM changed: %#v", after)
			}
		})
	}
}

func TestAgentVMWording(t *testing.T) {
	h := spotTestHost(t, spotTestServer(t), false)
	create := func(kind, machine string) *ComputeInstance {
		return h.ComputeCreateAgentVM(testSpotZone, "lmgcp-wording-fixture", machine, testSpotImage, 20, "worker", spotTestPublicKey(t), "#!/bin/sh\ntrue\n", kind, "default", "", "")
	}
	if create("normal", "n2-standard-64"); !strings.HasPrefix(h.LastError(), "VM machine type must be") {
		t.Errorf("a normal VM is not called a Spot VM: %s", h.LastError())
	}
	if create("spot", "n2-standard-64"); !strings.HasPrefix(h.LastError(), "Spot VM machine type must be") {
		t.Errorf("a Spot VM is called one: %s", h.LastError())
	}

	// The create succeeds and every read of the new VM after it fails.
	server := spotTestServer(t)
	h = spotTestHost(t, server, false)
	origin, err := url.Parse(server.URL())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(origin)
	created := false
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if created && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/lmgcp-wording-fixture") {
			http.Error(w, `{"error":{"code":403,"message":"read refused"}}`, http.StatusForbidden)
			return
		}
		created = created || r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances")
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	h.computeSvc, err = compute.NewService(context.Background(), option.WithEndpoint(front.URL+"/_svc/compute/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	vm := create("normal", "e2-medium")
	message := h.LastError()
	if !created || vm.StatusVal != "ERROR" || !strings.Contains(message, "state is unknown") || !strings.Contains(message, "--action status") ||
		strings.Contains(message, "not created by this recipe") || strings.Contains(message, "Spot") {
		t.Fatalf("a failed read after a create must say unknown: %#v (%s)", vm, message)
	}
	if instance, err := h.computeSvc.Instances.Get(h.projectID, testSpotZone, "lmgcp-wording-fixture").Do(); err == nil || instance != nil {
		t.Fatal("the fixture did not refuse the read")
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

func TestAgentVMChangesKindInPlace(t *testing.T) {
	server := spotTestServer(t)
	creator := spotTestHost(t, server, false)
	later := spotTestHost(t, server, false)
	old := createTestSpotVM(t, creator)
	if creator.LastError() != "" {
		t.Fatal(creator.LastError())
	}
	get := func() *compute.Instance {
		t.Helper()
		instance, err := later.computeSvc.Instances.Get(later.projectID, testSpotZone, old.NameVal).Do()
		if err != nil {
			t.Fatal(err)
		}
		return instance
	}
	before := get()
	if later.ComputeAgentVMAction(testSpotZone, old.NameVal, "make-normal") || !strings.Contains(later.LastError(), "stop it before") {
		t.Fatalf("changed a running VM: %s", later.LastError())
	}
	if vm := get(); vm.Scheduling.ProvisioningModel != "SPOT" || vm.Labels[agentVMLabelKey] != "" {
		t.Fatalf("a refused change touched the VM: %#v %v", vm.Scheduling, vm.Labels)
	}
	if !later.ComputeAgentVMAction(testSpotZone, old.NameVal, "stop") {
		t.Fatal(later.LastError())
	}
	for _, step := range []struct{ action, model, termination, maintenance string }{
		{"make-normal", "STANDARD", "", "MIGRATE"},
		{"make-normal", "STANDARD", "", "MIGRATE"},
		{"make-spot", "SPOT", "STOP", "TERMINATE"},
		{"make-normal", "STANDARD", "", "MIGRATE"},
	} {
		if !later.ComputeAgentVMAction(testSpotZone, old.NameVal, step.action) || later.LastError() != "" {
			t.Fatalf("%s: %s", step.action, later.LastError())
		}
		vm := get()
		s := vm.Scheduling
		if s.ProvisioningModel != step.model || s.InstanceTerminationAction != step.termination || s.OnHostMaintenance != step.maintenance ||
			s.Preemptible != (step.model == "SPOT") || s.AutomaticRestart == nil || *s.AutomaticRestart != (step.model == "STANDARD") {
			t.Fatalf("after %s: %#v", step.action, s)
		}
		if vm.Id != before.Id || vm.Status != "TERMINATED" || vm.Labels[agentVMLabelKey] != agentVMLabelValue || len(vm.Labels) != len(before.Labels)+1 {
			t.Fatalf("after %s: id %d, %s, labels %v", step.action, vm.Id, vm.Status, vm.Labels)
		}
		for key, value := range before.Labels {
			if vm.Labels[key] != value {
				t.Fatalf("after %s label %s changed: %v", step.action, key, vm.Labels)
			}
		}
	}
	// The changed VM is still the recipe's.
	for _, action := range []string{"start", "stop", "delete"} {
		if !later.ComputeAgentVMAction(testSpotZone, old.NameVal, action) {
			t.Fatalf("%s of the standard VM: %s", action, later.LastError())
		}
	}
}

func TestAgentVMReplacesOnlyTheStartupScript(t *testing.T) {
	server := spotTestServer(t)
	creator := spotTestHost(t, server, false)
	later := spotTestHost(t, server, false)
	old := createTestSpotVM(t, creator)
	if creator.LastError() != "" {
		t.Fatal(creator.LastError())
	}
	items := func() map[string]string {
		t.Helper()
		instance, err := later.computeSvc.Instances.Get(later.projectID, testSpotZone, old.NameVal).Do()
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]string{}
		for _, item := range instance.Metadata.Items {
			values[item.Key] = *item.Value
		}
		return values
	}
	before := items()
	script := "#!/bin/sh\necho newer\n"
	for range 2 {
		if !later.ComputeAgentVMSetStartup(testSpotZone, old.NameVal, script) || later.LastError() != "" {
			t.Fatal(later.LastError())
		}
	}
	after := items()
	if len(after) != len(before) || after["startup-script"] != script {
		t.Fatalf("metadata after: %v", after)
	}
	for key, value := range before {
		if key != "startup-script" && after[key] != value {
			t.Fatalf("item %s changed", key)
		}
	}
	if later.ComputeAgentVMSetStartup(testSpotZone, old.NameVal, "") || later.ComputeAgentVMSetStartup(testSpotZone, "other-vm", script) {
		t.Fatal("accepted an empty script or a name that is not the recipe's")
	}
}
