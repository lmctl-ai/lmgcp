// SPDX-License-Identifier: MIT

package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lmctl-ai/lmgcp/internal/safety"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

type computeTestTransport func(*http.Request) (*http.Response, error)

func (t computeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }

func TestComputeMutationRetries(t *testing.T) {
	server := spotTestServer(t)
	h := spotTestHost(t, server, false)
	var action string
	var submitIDs []string
	var waits int
	transport := computeTestTransport(func(r *http.Request) (*http.Response, error) {
		isWait := strings.HasSuffix(r.URL.Path, "/wait")
		if isWait {
			waits++
			switch waits {
			case 1:
				return nil, syscall.ECONNRESET
			case 2:
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader("temporarily unavailable")),
				}, nil
			}
		}
		res, err := http.DefaultTransport.RoundTrip(r)
		if !isWait && r.Method != http.MethodGet {
			submitIDs = append(submitIDs, r.URL.Query().Get("requestId"))
			if len(submitIDs) == 1 && err == nil {
				// Drop the reply after the fake accepted the mutation.
				res.Body.Close()
				return nil, syscall.ECONNRESET
			}
		}
		return res, err
	})
	var err error
	h.computeSvc, err = compute.NewService(context.Background(), option.WithEndpoint(server.ServiceEndpoint("compute")),
		option.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if len(submitIDs) != 2 || submitIDs[0] == "" || submitIDs[0] != submitIDs[1] || waits != 3 {
			t.Fatalf("%s submits=%v waits=%d, want two identical request IDs and three waits", action, submitIDs, waits)
		}
		if id, err := uuid.Parse(submitIDs[0]); err != nil || id == uuid.Nil {
			t.Fatalf("%s invalid request ID %q", action, submitIDs[0])
		}
	}
	action = "create"
	if vm := createTestSpotVM(t, h); vm.StatusVal != "RUNNING" {
		t.Fatal(h.LastError())
	}
	check()
	firstID := submitIDs[0]
	charged := h.EstimatedCostUSD()
	if vm := createTestSpotVM(t, h); vm.StatusVal != "RUNNING" || h.LastError() != "" ||
		len(submitIDs) != 2 || h.EstimatedCostUSD() != charged || h.LedgerCount() != 1 {
		t.Fatalf("repeated create did not report the existing VM: %#v (%s)", vm, h.LastError())
	}
	for _, step := range []struct {
		action, status string
		mutate         func(string, string) bool
	}{
		{"stop", "TERMINATED", h.ComputeStopInstance},
		{"start", "RUNNING", h.ComputeStartInstance},
		{"delete", "NOT_FOUND", h.ComputeDeleteInstance},
	} {
		action, submitIDs, waits = step.action, nil, 0
		if !step.mutate(testSpotZone, testSpotName) {
			t.Fatalf("%s: %s", action, h.LastError())
		}
		check()
		if submitIDs[0] == firstID {
			t.Fatalf("%s reused another operation's request ID", action)
		}
		if vm := h.ComputeGetInstance(testSpotZone, testSpotName); vm.StatusVal != step.status {
			t.Fatalf("%s status %s, want %s", action, vm.StatusVal, step.status)
		}
	}
}

func TestComputeCreateConflictReturnsExisting(t *testing.T) {
	server := spotTestServer(t)
	h := spotTestHost(t, server, false)
	if vm := createTestSpotVM(t, h); vm.StatusVal != "RUNNING" {
		t.Fatal(h.LastError())
	}
	later := spotTestHost(t, server, true)
	gets := 0
	transport := computeTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			gets++
			if gets == 1 {
				// Simulate absence followed by another run winning the race.
				return &http.Response{
					StatusCode: http.StatusNotFound, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader("not found yet")),
				}, nil
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	var err error
	later.computeSvc, err = compute.NewService(context.Background(),
		option.WithEndpoint(server.ServiceEndpoint("compute")), option.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	vm := createTestSpotVM(t, later)
	if vm.StatusVal != "RUNNING" || vm.LabelsVal[safety.TestLabelKey] != h.RunID() ||
		later.LastError() != "" || later.LedgerCount() != 0 || gets != 2 {
		t.Fatalf("create conflict did not return the existing VM without taking ownership: %#v (%s)", vm, later.LastError())
	}
}

func TestComputeWaitDeadlineAndUnknownOutcome(t *testing.T) {
	server := spotTestServer(t)
	h := spotTestHost(t, server, true)
	waitStatus := http.StatusServiceUnavailable
	transport := computeTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/wait") {
			return &http.Response{StatusCode: waitStatus, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader("wait unavailable"))}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	var err error
	h.computeSvc, err = compute.NewService(context.Background(), option.WithEndpoint(server.ServiceEndpoint("compute")),
		option.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = h.waitComputeOperation(ctx, testSpotZone, &compute.Operation{Name: "op-test", Status: "PENDING"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait ended before its deadline: %v", err)
	}
	// An access error prevents further polling but cannot resolve a submitted create.
	waitStatus = http.StatusForbidden
	if vm := createTestSpotVM(t, h); vm.StatusVal != "ERROR" || !strings.Contains(h.LastError(), "outcome is unknown") ||
		!strings.Contains(h.LastError(), "--action status") || !strings.Contains(h.LastError(), testSpotName) {
		t.Fatalf("missing actionable unknown-outcome error: %s: %s", vm.StatusVal, h.LastError())
	}
	journal, err := safety.LoadJournal(h.RecoveryPath())
	if err != nil {
		t.Fatal(err)
	}
	if last := journal.Records[len(journal.Records)-1]; last.Event != safety.EventIntent {
		t.Fatalf("unknown create did not preserve intent: %#v", last)
	}
}

func TestSweepVerifiesComputeOwnershipOverHTTP(t *testing.T) {
	const ordinary, kept, foreign, unsafe, absent = "lmgcp-ordinary", "lmgcp-kept", "lmgcp-foreign", "unprefixed", "lmgcp-absent"
	instances := map[string]map[string]string{
		ordinary: {safety.TestLabelKey: "run-sweep"},
		kept:     {safety.TestLabelKey: "run-sweep", safety.KeepLabelKey: "true"},
		foreign:  {safety.TestLabelKey: "different-run"},
		unsafe:   {safety.TestLabelKey: "run-sweep"},
	}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		name := parts[len(parts)-1]
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			labels, ok := instances[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(&compute.Instance{Name: name, Labels: labels})
		case http.MethodDelete:
			if name != ordinary {
				t.Errorf("attempted to delete protected VM %q", name)
			}
			delete(instances, name)
			_ = json.NewEncoder(w).Encode(&compute.Operation{Name: "op-delete", Status: "DONE"})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer endpoint.Close()
	t.Setenv("LMGCP_ENDPOINT", endpoint.URL)
	h, err := NewHostForSweep()
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.fakeSrv != nil || h.liveMode {
		t.Fatal("expected external loopback endpoint with real ownership verification")
	}
	if !h.SetRunID("run-sweep") {
		t.Fatal(h.LastError())
	}
	for _, name := range []string{ordinary, kept, foreign, unsafe, absent} {
		h.ledger.Record("compute_instance", testSpotZone, name, time.Now().Unix())
	}
	if entries := strings.Join(h.SweepDryRun(0), "\n"); !strings.Contains(entries, ordinary) ||
		strings.Contains(entries, kept) || strings.Contains(entries, unsafe) {
		t.Fatalf("unexpected dry-run sweep candidates: %s", entries)
	}
	deleted, missing, retained := h.SweepDeleteDetailed(0)
	if deleted != 1 || missing != 1 || retained != 2 {
		t.Fatalf("sweep deleted=%d missing=%d retained=%d", deleted, missing, retained)
	}
}
