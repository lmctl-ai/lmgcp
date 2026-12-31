// SPDX-License-Identifier: MIT

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/lmctl-ai/lmgcp/internal/safety"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

const (
	computeOperationTimeout = 5 * time.Minute
	computePollInterval     = 500 * time.Millisecond
)

// existingComputeInstance returns nil only when the provider confirms absence.
func (h *Host) existingComputeInstance(zone, name string) *ComputeInstance {
	vm, err := h.computeSvc.Instances.Get(h.projectID, zone, name).Do()
	var apiErr *googleapi.Error
	switch {
	case err == nil:
		h.clearErr()
		return toComputeInstance(vm)
	case errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound:
		return nil
	default:
		h.fail(err)
		return failedComputeInstance(zone, name)
	}
}

func (h *Host) insertComputeInstance(zone string, req *compute.Instance) *ComputeInstance {
	const kind = "compute_instance"
	name := req.Name
	if err := h.ledger.Begin(kind, zone, name); err != nil {
		h.fail(err)
		return failedComputeInstance(zone, name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), computeOperationTimeout)
	defer cancel()

	op, err, uncertain := submitComputeOperation(ctx, func(ctx context.Context, id string) (*compute.Operation, error) {
		return h.computeSvc.Instances.Insert(h.projectID, zone, req).RequestId(id).Context(ctx).Do()
	})
	if err != nil {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusConflict {
			if existing := h.existingComputeInstance(zone, name); existing != nil && existing.StatusVal != "ERROR" {
				h.ledger.FailIntent(kind, zone, name, "instance already exists")
				return existing
			}
		}
		if uncertain {
			h.fail(computeOutcomeUnknown("create", zone, name, err))
		} else {
			h.fail(err)
			h.ledger.FailIntent(kind, zone, name, h.LastError())
		}
		return failedComputeInstance(zone, name)
	}

	op, err = h.waitComputeOperation(ctx, zone, op)
	if err != nil {
		h.fail(computeOutcomeUnknown("create", zone, name, err))
		return failedComputeInstance(zone, name)
	}
	if err := computeOperationError(op); err != nil {
		h.fail(err)
		h.ledger.FailIntent(kind, zone, name, h.LastError())
		// A racing insert may report its conflict in the completed operation.
		if computeOperationConflict(op) {
			if existing := h.existingComputeInstance(zone, name); existing != nil {
				return existing
			}
		}
		return failedComputeInstance(zone, name)
	}

	h.ledger.Record(kind, zone, name, h.createdAt())
	if req.Labels[safety.KeepLabelKey] == "true" {
		h.ledger.RetainRecord(kind, zone, name, safety.KeepReason)
	}
	return h.ComputeGetInstance(zone, name)
}

type computeSubmit func(context.Context, string) (*compute.Operation, error)

// The third result indicates that a failed submission may have reached Google.
func submitComputeOperation(ctx context.Context, submit computeSubmit) (*compute.Operation, error, bool) {
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("generate Compute Engine request ID: %w", err), false
	}
	retried := false
	op, err := retryComputeCall(ctx, func() (*compute.Operation, error) {
		op, err := submit(ctx, id.String())
		retried = retried || retryableComputeError(err)
		return op, err
	})
	var apiErr *googleapi.Error
	uncertain := err != nil && (retried || !errors.As(err, &apiErr) || !definiteCreateFailure(apiErr))
	return op, err, uncertain
}

func (h *Host) mutateComputeInstance(action, zone, name string, submit computeSubmit) bool {
	ctx, cancel := context.WithTimeout(context.Background(), computeOperationTimeout)
	defer cancel()

	op, err, uncertain := submitComputeOperation(ctx, submit)
	if err != nil {
		if uncertain {
			err = computeOutcomeUnknown(action, zone, name, err)
		}
		h.fail(err)
		return false
	}
	op, err = h.waitComputeOperation(ctx, zone, op)
	if err != nil {
		h.fail(computeOutcomeUnknown(action, zone, name, err))
		return false
	}
	err = computeOperationError(op)
	h.fail(err)
	return err == nil
}

func computeOutcomeUnknown(action, zone, name string, err error) error {
	return fmt.Errorf("Compute Engine %s outcome is unknown for %s/%s; check with --action status in the same project and zone: %w", action, zone, name, err)
}

func (h *Host) waitComputeOperation(ctx context.Context, zone string, op *compute.Operation) (*compute.Operation, error) {
	for op != nil && op.Status != "DONE" && op.Name != "" {
		operationName := op.Name
		var err error
		op, err = retryComputeCall(ctx, func() (*compute.Operation, error) {
			return h.computeSvc.ZoneOperations.Wait(h.projectID, zone, operationName).Context(ctx).Do()
		})
		if err != nil {
			return nil, fmt.Errorf("wait for Compute Engine zone operation %s: %w", operationName, err)
		}
		if op.Status != "DONE" {
			if err := pauseComputePoll(ctx); err != nil {
				return nil, err
			}
		}
	}
	if op == nil || op.Status != "DONE" {
		return nil, fmt.Errorf("Compute Engine returned an incomplete zone operation without a name")
	}
	return op, nil
}

func retryComputeCall(ctx context.Context, call func() (*compute.Operation, error)) (*compute.Operation, error) {
	for ctx.Err() == nil {
		op, err := call()
		if !retryableComputeError(err) {
			return op, err
		}
		if deadline := pauseComputePoll(ctx); deadline != nil {
			return nil, fmt.Errorf("%w (last error: %v)", deadline, err)
		}
	}
	return nil, ctx.Err()
}

func retryableComputeError(err error) bool {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == 408 || apiErr.Code == 429 || (apiErr.Code >= 500 && apiErr.Code < 600)
	}
	var netErr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
		(errors.As(err, &netErr) && netErr.Timeout())
}

func pauseComputePoll(ctx context.Context) error {
	timer := time.NewTimer(computePollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func computeOperationConflict(op *compute.Operation) bool {
	if op.HttpErrorStatusCode == http.StatusConflict {
		return true
	}
	if op.Error != nil {
		for _, detail := range op.Error.Errors {
			if detail.Code == "RESOURCE_ALREADY_EXISTS" || detail.Code == "ALREADY_EXISTS" {
				return true
			}
		}
	}
	return false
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
