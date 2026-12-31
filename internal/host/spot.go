// SPDX-License-Identifier: MIT

package host

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lmctl-ai/lmgcp/internal/safety"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/compute/v1"
)

var (
	spotName    = regexp.MustCompile(`^lmgcp-[a-z0-9]([a-z0-9-]{0,55}[a-z0-9])?$`)
	spotZone    = regexp.MustCompile(`^[a-z]+-[a-z0-9]+-[a-z]$`)
	spotImage   = regexp.MustCompile(`^projects/[a-z0-9][a-z0-9-]*/global/images/(family/)?[a-z0-9][a-z0-9-]*$`)
	spotSSHUser = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

// Rough public us-central1 Spot rates in USD/hour. Spot prices can change.
var spotHourlyUSD = map[string]float64{
	"e2-medium":     0.010,
	"e2-standard-2": 0.020,
	"e2-standard-4": 0.040,
}

func (h *Host) ComputeCreateSpotVM(zone, name, machineType, image string, diskGB int64, sshUser, sshPublicKey, startupScript string) *ComputeInstance {
	if zone == "" {
		zone = h.zone
	}
	if err := validateSpotVM(zone, name, machineType, image, diskGB, sshUser, sshPublicKey, startupScript); err != nil {
		h.fail(err)
		return failedComputeInstance(zone, name)
	}
	if err := h.ledger.ChargeSpotVM(machineType, name, spotHourlyUSD[machineType], diskGB); err != nil {
		h.fail(err)
		return failedComputeInstance(zone, name)
	}

	req := &compute.Instance{
		Name:        name,
		MachineType: "zones/" + zone + "/machineTypes/" + machineType,
		Labels:      h.ledger.EnrichLabels(map[string]string{safety.KeepLabelKey: "true"}, h.createdAt()),
		Scheduling: &compute.Scheduling{
			ProvisioningModel: "SPOT", InstanceTerminationAction: "STOP",
			AutomaticRestart: new(false), OnHostMaintenance: "TERMINATE",
		},
		Disks: []*compute.AttachedDisk{{
			Boot: true, AutoDelete: true, Type: "PERSISTENT",
			InitializeParams: &compute.AttachedDiskInitializeParams{
				SourceImage: image, DiskSizeGb: diskGB, DiskType: "zones/" + zone + "/diskTypes/pd-balanced",
			},
		}},
		NetworkInterfaces: []*compute.NetworkInterface{{
			Network:       "global/networks/default",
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
	if !h.beginResource("compute_instance", zone, name) {
		return failedComputeInstance(zone, name)
	}
	if !h.insertComputeInstance(zone, req) {
		return failedComputeInstance(zone, name)
	}
	h.ledger.RetainRecord("compute_instance", zone, name, safety.KeepReason)
	return h.ComputeGetInstance(zone, name)
}

func validateSpotVM(zone, name, machineType, image string, diskGB int64, sshUser, sshPublicKey, startupScript string) error {
	switch {
	case !spotName.MatchString(name):
		return fmt.Errorf("Spot VM name must be a valid Compute Engine name starting with lmgcp-")
	case !spotZone.MatchString(zone):
		return fmt.Errorf("Spot VM zone must be a Compute Engine zone name")
	case spotHourlyUSD[machineType] == 0:
		return fmt.Errorf("Spot VM machine type must be e2-medium, e2-standard-2, or e2-standard-4")
	case !spotImage.MatchString(image):
		return fmt.Errorf("Spot VM image must be a projects/.../global/images/ image or family reference")
	case diskGB < 10 || diskGB > 100:
		return fmt.Errorf("Spot VM disk size must be 10 to 100 GB")
	case !spotSSHUser.MatchString(sshUser):
		return fmt.Errorf("Spot VM SSH user must be a Unix username")
	case strings.ContainsAny(sshPublicKey, "\r\n\x00"):
		return fmt.Errorf("Spot VM SSH public key must be one line")
	case safety.RedactSecrets(startupScript) != startupScript:
		return fmt.Errorf("Spot VM startup script contains a recognized secret")
	}
	fields := strings.Fields(sshPublicKey)
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(sshPublicKey))
	if err != nil || len(fields) < 2 || fields[0] != key.Type() || len(options) != 0 || len(rest) != 0 {
		return fmt.Errorf("Spot VM SSH public key must be one OpenSSH public key without options")
	}
	return nil
}

func failedComputeInstance(zone, name string) *ComputeInstance {
	return &ComputeInstance{NameVal: name, ZoneVal: zone, StatusVal: "ERROR", LabelsVal: map[string]string{}}
}

func (h *Host) insertComputeInstance(zone string, req *compute.Instance) bool {
	op, err := h.computeSvc.Instances.Insert(h.projectID, zone, req).Do()
	if err != nil {
		h.fail(err)
	}
	h.mu.Lock()
	// A wait failure does not imply that the create failed. Keep ambiguous
	// intents in the journal and disassociate them from later HTTP errors.
	if h.pendingKind == "compute_instance" && h.pendingLoc == zone && h.pendingName == req.Name {
		h.pendingKind, h.pendingLoc, h.pendingName = "", "", ""
	}
	h.mu.Unlock()
	if err != nil {
		return false
	}
	op, err = h.waitComputeOperation(zone, op)
	if err != nil {
		h.fail(err)
		return false
	}
	if err := computeOperationError(op); err != nil {
		h.fail(err)
		h.ledger.FailIntent("compute_instance", zone, req.Name, h.LastError())
		return false
	}
	h.confirmResource("compute_instance", zone, req.Name)
	return true
}

func (h *Host) finishComputeOperation(zone string, op *compute.Operation, err error) bool {
	if err == nil {
		op, err = h.waitComputeOperation(zone, op)
	}
	if err == nil {
		err = computeOperationError(op)
	}
	h.fail(err)
	return err == nil
}

func (h *Host) waitComputeOperation(zone string, op *compute.Operation) (*compute.Operation, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for op != nil && op.Status != "DONE" && op.Name != "" {
		var err error
		op, err = h.computeSvc.ZoneOperations.Wait(h.projectID, zone, op.Name).Context(ctx).Do()
		if err != nil {
			return nil, fmt.Errorf("wait for Compute Engine zone operation: %w", err)
		}
		if op.Status != "DONE" {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("wait for Compute Engine zone operation: %w", ctx.Err())
			case <-time.After(time.Second):
			}
		}
	}
	if op == nil || op.Status != "DONE" {
		return nil, fmt.Errorf("Compute Engine returned an incomplete zone operation without a name")
	}
	return op, nil
}

func computeOperationError(op *compute.Operation) error {
	if op.Error != nil && len(op.Error.Errors) > 0 {
		var details []string
		for _, e := range op.Error.Errors {
			details = append(details, e.Code+": "+e.Message)
		}
		return fmt.Errorf("Compute Engine operation %s failed: %s", op.Name, strings.Join(details, "; "))
	}
	if op.HttpErrorStatusCode != 0 {
		return fmt.Errorf("Compute Engine operation %s failed (HTTP %d): %s", op.Name, op.HttpErrorStatusCode, op.HttpErrorMessage)
	}
	return nil
}
