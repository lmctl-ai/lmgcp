// SPDX-License-Identifier: MIT

package host

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lmctl-ai/lmgcp/internal/fakegcp"
	"github.com/lmctl-ai/lmgcp/internal/safety"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

const (
	testSpotZone  = "us-central1-a"
	testSpotName  = "lmgcp-spot-test"
	testSpotImage = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64"
)

func spotTestServer(t *testing.T) *fakegcp.Server {
	t.Helper()
	t.Setenv("LMGCP_ENDPOINT", "")
	t.Setenv("LMGCP_STATE_DIR", filepath.Join(t.TempDir(), "state"))
	server, err := fakegcp.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return server
}

func spotTestHost(t *testing.T, server *fakegcp.Server, journal bool) *Host {
	t.Helper()
	h, err := newHost(false, journal, server)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

func spotTestPublicKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func createTestSpotVM(t *testing.T, h *Host) *ComputeInstance {
	t.Helper()
	return h.ComputeCreateSpotVM(testSpotZone, testSpotName, "e2-standard-4", testSpotImage, 42, "worker", spotTestPublicKey(t), "#!/bin/sh\necho ready\n")
}

func TestSpotVMRequest(t *testing.T) {
	server := spotTestServer(t)
	h := spotTestHost(t, server, false)
	origin, err := url.Parse(server.URL())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(origin)
	requests := make(chan []byte, 1)
	capture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances") {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read insert request", http.StatusBadRequest)
				return
			}
			requests <- body
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		proxy.ServeHTTP(w, r)
	}))
	defer capture.Close()
	h.computeSvc, err = compute.NewService(context.Background(),
		option.WithEndpoint(capture.URL+"/_svc/compute/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	key := spotTestPublicKey(t)
	const startup = "#!/bin/sh\necho ready\n"
	vm := h.ComputeCreateSpotVM(testSpotZone, testSpotName, "e2-standard-4", testSpotImage, 42, "worker", key+" operator@workstation", startup) // the comment must not reach the VM
	if h.LastError() != "" || vm.StatusVal != "RUNNING" || vm.ProvisioningModelVal != "SPOT" || vm.ExternalIPVal == "" || vm.DiskGBVal != 42 {
		t.Fatalf("unexpected VM snapshot: %#v, error: %s", vm, h.LastError())
	}

	var body []byte
	select {
	case body = <-requests:
	default:
		t.Fatal("no insert request captured")
	}
	var req compute.Instance
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	if req.MachineType != "zones/"+testSpotZone+"/machineTypes/e2-standard-4" ||
		req.Labels[safety.KeepLabelKey] != "true" || req.Labels[safety.TestLabelKey] != h.RunID() {
		t.Fatalf("unexpected machine type or labels: %q %v", req.MachineType, req.Labels)
	}
	if s := req.Scheduling; s == nil || s.ProvisioningModel != "SPOT" ||
		s.InstanceTerminationAction != "STOP" || s.OnHostMaintenance != "TERMINATE" ||
		s.AutomaticRestart == nil || *s.AutomaticRestart {
		t.Fatalf("unexpected scheduling: %#v", req.Scheduling)
	}
	if len(req.Disks) != 1 || !req.Disks[0].Boot || !req.Disks[0].AutoDelete {
		t.Fatalf("expected an auto-deleting boot disk: %#v", req.Disks)
	}
	disk := req.Disks[0].InitializeParams
	if disk == nil || disk.SourceImage != testSpotImage || disk.DiskSizeGb != 42 || disk.DiskType != "zones/"+testSpotZone+"/diskTypes/pd-balanced" {
		t.Fatalf("unexpected disk: %#v", disk)
	}
	if len(req.NetworkInterfaces) != 1 {
		t.Fatal("expected exactly one network interface")
	}
	nic := req.NetworkInterfaces[0]
	if nic.Network != "global/networks/default" || nic.NetworkIP != "" || len(nic.AccessConfigs) != 1 ||
		nic.AccessConfigs[0].NatIP != "" || nic.AccessConfigs[0].Type != "ONE_TO_ONE_NAT" {
		t.Fatalf("expected default VPC and ephemeral IPv4: %#v", nic)
	}
	if req.ServiceAccounts == nil || len(req.ServiceAccounts) != 0 {
		t.Fatal("expected an explicit empty serviceAccounts array")
	}
	if s := req.ShieldedInstanceConfig; s == nil || !s.EnableSecureBoot || !s.EnableVtpm || !s.EnableIntegrityMonitoring {
		t.Fatalf("expected shielded VM: %#v", s)
	}
	metadata := make(map[string]string)
	for _, item := range req.Metadata.Items {
		metadata[item.Key] = *item.Value
	}
	if len(metadata) != 4 || metadata["ssh-keys"] != "worker:"+key || metadata["startup-script"] != startup ||
		metadata["block-project-ssh-keys"] != "true" || metadata["enable-oslogin"] != "false" {
		t.Fatal("unexpected SSH or startup metadata")
	}
	if report := h.CostReport(); !strings.Contains(report, "recurring estimate") ||
		!strings.Contains(report, "Spot $0.0400/hour") || !strings.Contains(report, "disk $4.20/month") {
		t.Fatalf("missing recurring rates: %s", report)
	}
}

func TestSpotVMRefusals(t *testing.T) {
	server := spotTestServer(t)
	h := spotTestHost(t, server, false)
	key := spotTestPublicKey(t)
	for _, tc := range []struct {
		name, machine, user, publicKey, startup string
		diskGB                                  int64
		want                                    string
	}{
		{"lmgcp_underscore", "e2-medium", "worker", key, "", 20, "name"},
		{testSpotName, "e2-micro", "worker", key, "", 20, "machine type"},
		{testSpotName, "e2-medium", "worker", key, "", 9, "disk size"},
		{testSpotName, "e2-medium", "worker", key, "", 101, "disk size"},
		{testSpotName, "e2-medium", "worker:other", key, "", 20, "SSH user"},
		{testSpotName, "e2-medium", "worker", "invalid", "", 20, "SSH public key"},
		{testSpotName, "e2-medium", "worker", key + "\n" + key, "", 20, "one line"},
		{testSpotName, "e2-medium", "worker", " " + key, "", 20, "surrounding whitespace"},
		{testSpotName, "e2-medium", "worker", key + " ", "", 20, "surrounding whitespace"},
		{testSpotName, "e2-medium", "worker", key, strings.Repeat("é", 128*1024+1), 20, "256 KiB"},
		{testSpotName, "e2-medium", "worker", key, "export API_KEY='synthetic fixture'", 20, "recognized secret"},
		{testSpotName, "e2-medium", "worker", key, "X=1; DEPLOY_TOKEN=synthetic", 20, "recognized secret"},
		{testSpotName, "e2-medium", "worker", key, "DEPLOY_SECRET=\"synthetic fixture\"", 20, "recognized secret"},
		{testSpotName, "e2-medium", "worker", key, "DB_PASSWORD='synthetic fixture'", 20, "recognized secret"},
		{testSpotName, "e2-medium", "worker", key, "echo sk-" + "synthetic-fixture", 20, "recognized secret"},
		{testSpotName, "e2-medium", "worker", "no-pty " + key, "", 20, "without options"},
		{testSpotName, "e2-medium", "worker", key, "password=synthetic", 20, "recognized secret"},
	} {
		vm := h.ComputeCreateSpotVM(testSpotZone, tc.name, tc.machine, testSpotImage, tc.diskGB, tc.user, tc.publicKey, tc.startup)
		if vm.StatusVal != "ERROR" || !strings.Contains(h.LastError(), tc.want) || strings.Contains(h.LastError(), "synthetic") {
			t.Fatalf("expected refusal for %s, got %s: %s", tc.want, vm.StatusVal, h.LastError())
		}
	}
	if !h.SetCostCapUSD(0.0001) {
		t.Fatal(h.LastError())
	}
	if vm := createTestSpotVM(t, h); vm.StatusVal != "ERROR" || !strings.Contains(h.LastError(), "cost cap exceeded") {
		t.Fatalf("expected cost cap refusal, got %s: %s", vm.StatusVal, h.LastError())
	}
	if h.LedgerCount() != 0 || h.EstimatedCostUSD() != 0 {
		t.Fatal("refused VM creation was recorded")
	}
	if vm := h.ComputeGetInstance(testSpotZone, testSpotName); vm.StatusVal != "NOT_FOUND" {
		t.Fatal("refused VM was created")
	}
}

func TestSpotStartupAllowsRuntimeValues(t *testing.T) {
	key := spotTestPublicKey(t)
	for _, startup := range []string{
		"export APP_KEY=\"$RUNTIME_VALUE\"",
		"export APP_TOKEN=$(cat \"$TOKEN_FILE\")",
		strings.Repeat("x", 256*1024),
	} {
		if err := validateRetainedVM("Spot VM", testSpotZone, testSpotName, "e2-medium", testSpotImage, 20, "worker", key, startup); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKeptSpotVMAcrossRunsAndSweep(t *testing.T) {
	server := spotTestServer(t)
	first := spotTestHost(t, server, true)
	first.SetAutoCleanup(true)
	journal := first.RecoveryPath()
	if vm := createTestSpotVM(t, first); vm.StatusVal != "RUNNING" || first.LedgerCount() != 1 {
		t.Fatalf("create kept VM: %s: %s", vm.StatusVal, first.LastError())
	}
	if !first.ComputeSetInstanceLabels(testSpotZone, testSpotName, map[string]string{"purpose": "test", safety.KeepLabelKey: "false"}) ||
		first.ComputeGetInstance(testSpotZone, testSpotName).LabelsVal[safety.KeepLabelKey] != "true" {
		t.Fatal("updating a kept VM's labels removed its keep label")
	}
	if vm := first.ComputeCreateInstance(testSpotZone, "lmgcp-ordinary", "e2-micro", "debian-12"); vm.StatusVal != "RUNNING" {
		t.Fatalf("create ordinary VM: %s", first.LastError())
	}
	first.Close()

	recovery := spotTestHost(t, server, false)
	if err := recovery.LoadRecovery(journal); err != nil {
		t.Fatal(err)
	}
	if recovery.LedgerCount() != 1 || len(recovery.SweepDryRun(0)) != 0 || recovery.SweepDelete(0) != 0 {
		t.Fatal("only the kept VM should remain recorded, outside sweep")
	}
	if vm := recovery.ComputeGetInstance(testSpotZone, "lmgcp-ordinary"); vm.StatusVal != "NOT_FOUND" {
		t.Fatal("ordinary VM survived cleanup")
	}

	later := spotTestHost(t, server, false)
	if later.LedgerOwns("compute_instance", testSpotName) {
		t.Fatal("later run unexpectedly owns VM")
	}
	if later.ComputeSetInstanceLabels(testSpotZone, testSpotName, map[string]string{"extra": "value"}) {
		t.Fatal("later run unexpectedly allowed to set labels")
	}
	if !later.ComputeStopInstance(testSpotZone, testSpotName) {
		t.Fatal(later.LastError())
	}
	if vm := later.ComputeGetInstance(testSpotZone, testSpotName); vm.StatusVal != "TERMINATED" || vm.ExternalIPVal != "" {
		t.Fatalf("unexpected stopped VM: %#v", vm)
	}
	// Simulate an administrator changing labels between separate actions.
	setKeepLabel := func(value, run string) {
		t.Helper()
		setSpotTestLabels(t, later, testSpotName, map[string]string{safety.KeepLabelKey: value, safety.TestLabelKey: run})
	}
	setKeepLabel("false", first.RunID())
	if later.ComputeStartInstance(testSpotZone, testSpotName) {
		t.Fatal("cross-run start used stale keep authorization")
	}
	setKeepLabel("true", "")
	if later.ComputeStartInstance(testSpotZone, testSpotName) {
		t.Fatal("cross-run start allowed for a Spot VM without a run label")
	}
	setKeepLabel("true", first.RunID())
	if !later.ComputeStartInstance(testSpotZone, testSpotName) {
		t.Fatal(later.LastError())
	}
	if vm := later.ComputeGetInstance(testSpotZone, testSpotName); vm.StatusVal != "RUNNING" || vm.ExternalIPVal == "" {
		t.Fatalf("unexpected restarted VM: %#v", vm)
	}
	if !later.ComputeDeleteInstance(testSpotZone, testSpotName) {
		t.Fatal(later.LastError())
	}
	if vm := later.ComputeGetInstance(testSpotZone, testSpotName); vm.StatusVal != "NOT_FOUND" {
		t.Fatal("kept VM survived explicit deletion")
	}
	if containsName(later.ComputeListDisks(testSpotZone), testSpotName+"-boot") {
		t.Fatal("boot disk survived explicit deletion")
	}

	later.ComputeCreateInstance(testSpotZone, "lmgcp-unkept", "e2-micro", "debian-12")
	later.ComputeCreateInstance(testSpotZone, "lmgcp_underscore", "e2-micro", "debian-12")
	if !later.ComputeSetInstanceLabels(testSpotZone, "lmgcp-unkept", map[string]string{safety.KeepLabelKey: "true"}) ||
		later.ComputeGetInstance(testSpotZone, "lmgcp-unkept").LabelsVal[safety.KeepLabelKey] == "true" {
		t.Fatal("generic label setter allowed promotion to kept VM")
	}
	for _, name := range []string{"lmgcp_underscore", "lmgcp-unkept"} {
		setSpotTestLabels(t, later, name, map[string]string{safety.KeepLabelKey: "true", safety.TestLabelKey: later.RunID()})

		if recovery.ComputeStopInstance(testSpotZone, name) || recovery.ComputeStartInstance(testSpotZone, name) ||
			recovery.ComputeDeleteInstance(testSpotZone, name) {
			t.Fatalf("cross-run mutation allowed for %s", name)
		}
	}
}

func setSpotTestLabels(t *testing.T, h *Host, name string, labels map[string]string) {
	t.Helper()
	if !h.mutateComputeInstance("set labels", testSpotZone, name, func(ctx context.Context, id string) (*compute.Operation, error) {
		return h.computeSvc.Instances.SetLabels(h.projectID, testSpotZone, name,
			&compute.InstancesSetLabelsRequest{Labels: labels}).Context(ctx).RequestId(id).Do()
	}) {
		t.Fatal(h.LastError())
	}
}

func TestSpotVMZoneOperationErrors(t *testing.T) {
	server := spotTestServer(t)
	h := spotTestHost(t, server, true)
	const exhausted = "ZONE_RESOURCE_POOL_EXHAUSTED"
	server.FailNextInstanceOperation("insert", exhausted)
	if vm := createTestSpotVM(t, h); vm.StatusVal != "ERROR" || !strings.Contains(h.LastError(), exhausted) || h.LedgerCount() != 0 {
		t.Fatalf("failed operation treated as success: status=%s error=%s ledger=%d", vm.StatusVal, h.LastError(), h.LedgerCount())
	}
	journal, err := safety.LoadJournal(h.RecoveryPath())
	if err != nil {
		t.Fatal(err)
	}
	if last := journal.Records[len(journal.Records)-1]; last.Event != safety.EventFailed || !strings.Contains(last.Reason, exhausted) {
		t.Fatalf("failed create operation left an unresolved intent: %#v", last)
	}
	if vm := createTestSpotVM(t, h); vm.StatusVal != "RUNNING" {
		t.Fatal(h.LastError())
	}
	for _, tc := range []struct {
		action string
		mutate func(string, string) bool
	}{
		{"stop", h.ComputeStopInstance},
		{"start", h.ComputeStartInstance},
		{"delete", h.ComputeDeleteInstance},
	} {
		server.FailNextInstanceOperation(tc.action, exhausted)
		if tc.mutate(testSpotZone, testSpotName) || !strings.Contains(h.LastError(), exhausted) || h.LedgerCount() != 1 {
			t.Fatalf("failed %s operation lost error or ledger entry: %s", tc.action, h.LastError())
		}
	}
}
