// SPDX-License-Identifier: MIT

package host

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/lmctl-ai/lmgcp/internal/safety"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/compute/v1"
)

const spotExpansion = `\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\}|\([^()\r\n]*\))`

var (
	spotName             = regexp.MustCompile(`^lmgcp-[a-z0-9]([a-z0-9-]{0,55}[a-z0-9])?$`)
	spotZone             = regexp.MustCompile(`^[a-z]+-[a-z0-9]+-[a-z]$`)
	spotImage            = regexp.MustCompile(`^projects/[a-z0-9][a-z0-9-]*/global/images/(family/)?[a-z0-9][a-z0-9-]*$`)
	spotSSHUser          = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	spotSecretAssignment = regexp.MustCompile(`(?:^|[[:space:];&|()])([A-Za-z_][A-Za-z0-9_]*)[ \t]*\+?=`)
	spotVariableValue    = regexp.MustCompile(`^(?:` + spotExpansion + `|"` + spotExpansion + `")(?:[[:space:];&|)]|$)`)
	spotSecretToken      = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]+`)
)

// Rough public us-central1 Spot rates in USD/hour. Spot prices can change.
var spotHourlyUSD = map[string]float64{
	"e2-medium":     0.010,
	"e2-standard-2": 0.020,
	"e2-standard-4": 0.040,
}

func (h *Host) ComputeCreateSpotVM(zone, name, machineType, image string, diskGB int64, sshUser, sshPublicKey, startupScript string) *ComputeInstance {
	return h.createRetainedVM(zone, name, machineType, image, diskGB, sshUser, sshPublicKey, startupScript, "spot", "default", "", nil, false)
}

func (h *Host) createRetainedVM(zone, name, machineType, image string, diskGB int64, sshUser, sshPublicKey, startupScript, kind, network, subnet string, labels map[string]string, recipe bool) *ComputeInstance {
	if zone == "" {
		zone = h.zone
	}
	what := "Spot VM"
	if kind == "normal" {
		what = "VM"
	}
	if err := validateRetainedVM(what, zone, name, machineType, image, diskGB, sshUser, sshPublicKey, startupScript); err != nil {
		h.fail(err)
		return failedComputeInstance(zone, name)
	}
	if existing := h.existingComputeInstance(zone, name); existing != nil {
		return h.checkAgentVMCreate(existing, recipe)
	}
	// Any process on the VM can read its metadata: store the key without its comment, which often names a person and a computer.
	sshPublicKey = strings.Join(strings.Fields(sshPublicKey)[:2], " ")
	var subnetPath string
	if recipe {
		var err error
		if subnetPath, err = h.agentVMNetwork(zone, network, subnet); err != nil {
			h.fail(err)
			return failedComputeInstance(zone, name)
		}
	}
	scheduling := &compute.Scheduling{
		ProvisioningModel: "SPOT", InstanceTerminationAction: "STOP",
		AutomaticRestart: new(false), OnHostMaintenance: "TERMINATE",
	}
	charge := h.ledger.ChargeSpotVM
	hourly := spotHourlyUSD[machineType]
	if kind == "normal" {
		scheduling = &compute.Scheduling{ProvisioningModel: "STANDARD"}
		charge, hourly = h.ledger.ChargeStandardVM, standardHourlyUSD[machineType]
	}
	if err := charge(machineType, name, hourly, diskGB); err != nil {
		h.fail(err)
		return failedComputeInstance(zone, name)
	}
	labels = h.ledger.EnrichLabels(labels, h.createdAt())
	labels[safety.KeepLabelKey] = "true"
	if recipe {
		labels[agentVMLabelKey] = agentVMLabelValue
	}
	req := &compute.Instance{
		Name:        name,
		MachineType: "zones/" + zone + "/machineTypes/" + machineType,
		Labels:      labels,
		Scheduling:  scheduling,
		Disks: []*compute.AttachedDisk{{
			Boot: true, AutoDelete: true, Type: "PERSISTENT",
			InitializeParams: &compute.AttachedDiskInitializeParams{
				SourceImage: image, DiskSizeGb: diskGB, DiskType: "zones/" + zone + "/diskTypes/pd-balanced",
			},
		}},
		NetworkInterfaces: []*compute.NetworkInterface{{
			Network:       "global/networks/" + network,
			Subnetwork:    subnetPath,
			AccessConfigs: []*compute.AccessConfig{{Name: "External NAT", Type: "ONE_TO_ONE_NAT"}},
		}},
		// An empty explicit list prevents attaching the default service account.
		ServiceAccounts: []*compute.ServiceAccount{},
		ForceSendFields: []string{"ServiceAccounts"},
		ShieldedInstanceConfig: &compute.ShieldedInstanceConfig{
			EnableSecureBoot: true, EnableVtpm: true, EnableIntegrityMonitoring: true,
		},
		Metadata: &compute.Metadata{Items: []*compute.MetadataItems{
			{Key: "ssh-keys", Value: new(sshUser + ":" + sshPublicKey)},
			{Key: "startup-script", Value: new(startupScript)},
			{Key: "block-project-ssh-keys", Value: new("true")},
			{Key: "enable-oslogin", Value: new("false")},
		}},
	}
	vm := h.insertComputeInstance(zone, req)
	if vm.StatusVal == "NOT_FOUND" {
		// The create succeeded and only the read after it failed.
		h.fail(fmt.Errorf("%s %q was created, but its state is unknown because it could not be read; check with --action status in the same project and zone: %s", what, name, h.LastError()))
		return failedComputeInstance(zone, name)
	}
	return h.checkAgentVMCreate(vm, recipe)
}

// what names the VM in messages: "Spot VM", or "VM" for a normal one.
func validateRetainedVM(what, zone, name, machineType, image string, diskGB int64, sshUser, sshPublicKey, startupScript string) error {
	switch {
	case !spotName.MatchString(name):
		return fmt.Errorf("%s name must be a valid Compute Engine name starting with lmgcp-", what)
	case !spotZone.MatchString(zone):
		return fmt.Errorf("%s zone must be a Compute Engine zone name", what)
	case spotHourlyUSD[machineType] == 0:
		return fmt.Errorf("%s machine type must be e2-medium, e2-standard-2, or e2-standard-4", what)
	case !spotImage.MatchString(image):
		return fmt.Errorf("%s image must be a projects/.../global/images/ image or family reference", what)
	case diskGB < 10 || diskGB > 100:
		return fmt.Errorf("%s disk size must be 10 to 100 GB", what)
	case !spotSSHUser.MatchString(sshUser):
		return fmt.Errorf("%s SSH user must be a Unix username", what)
	case strings.TrimSpace(sshPublicKey) != sshPublicKey || strings.ContainsAny(sshPublicKey, "\r\n\x00"):
		return fmt.Errorf("%s SSH public key must be one line without surrounding whitespace", what)
	case len(startupScript) > 256*1024:
		return fmt.Errorf("%s startup script exceeds 256 KiB", what)
	case safety.RedactSecrets(startupScript) != startupScript || spotSecretToken.MatchString(startupScript) || spotLiteralSecret(startupScript):
		return fmt.Errorf("%s startup script contains a recognized secret", what)
	}
	fields := strings.Fields(sshPublicKey)
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(sshPublicKey))
	if err != nil || len(fields) < 2 || fields[0] != key.Type() || len(options) != 0 || len(rest) != 0 {
		return fmt.Errorf("%s SSH public key must be one OpenSSH public key without options", what)
	}
	return nil
}

// Startup scripts can reference environment variables. Reject inline values for
// names commonly used for credentials, including quoted shell assignments.
func spotLiteralSecret(script string) bool {
	for _, loc := range spotSecretAssignment.FindAllStringSubmatchIndex(script, -1) {
		name := strings.ToUpper(script[loc[2]:loc[3]])
		if !strings.HasSuffix(name, "_KEY") && !strings.HasSuffix(name, "_TOKEN") &&
			!strings.HasSuffix(name, "_SECRET") && !strings.HasSuffix(name, "PASSWORD") {
			continue
		}
		value := strings.TrimLeft(script[loc[1]:], " \t")
		if value != "" && !strings.ContainsRune("\r\n;|&)", rune(value[0])) && !spotVariableValue.MatchString(value) {
			return true
		}
	}
	return false
}

func failedComputeInstance(zone, name string) *ComputeInstance {
	return &ComputeInstance{NameVal: name, ZoneVal: zone, StatusVal: "ERROR", LabelsVal: map[string]string{}}
}
