// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/lmctl-ai/lmcloud/hostkit/invoke"
	lmcode "github.com/lmctl-ai/lmcode-go"
	"github.com/lmctl-ai/lmgcp/internal/membudget"
	"github.com/lmctl-ai/lmgcp/internal/operations"
	"github.com/lmctl-ai/lmgcp/schema"
)

const gcpUsage = `usage:
  lmgcp gcp services
  lmgcp gcp describe SERVICE OPERATION
  lmgcp gcp [--live] [--allow-mutations] [--dry-run] call SERVICE OPERATION PARAMS [OPTIONS]
  lmgcp gcp [--live] [--allow-mutations] [--dry-run] --lmcode FILE
  lmgcp gcp --lmcode-schema [--json] | --lmcode-signatures [--without-std]

PARAMS and OPTIONS are JSON objects; PARAMS '-' reads standard input.
`

type gcpCallHost struct{ live, allow, dry bool }

func gcpRegistry(h gcpCallHost, withoutStd bool) (*lmcode.Registry, error) {
	reg := lmcode.NewRegistry()
	if withoutStd {
		reg = lmcode.NewRegistryWithoutStd()
	}
	if err := reg.Context("gcp", "GoogleOperations"); err != nil {
		return nil, err
	}
	call := func(_ any, values []lmcode.Value) (lmcode.Value, error) {
		if len(values) != 4 {
			return lmcode.None(), lmcode.NewHostError("gcp.call expects service, operation, params and options")
		}
		result := operations.Execute(context.Background(), h.live, h.allow, h.dry, values[0].Str, values[1].Str, values[2].Str, values[3].Str)
		raw, err := json.Marshal(result)
		if err != nil {
			return lmcode.None(), lmcode.NewHostError("encoding Google operation result failed")
		}
		return lmcode.String(string(raw)), nil
	}
	if err := reg.Method("GoogleOperations", "call", []string{"string", "string", "string", "string"}, "string", call, lmcode.Dry[lmcode.Method](call)); err != nil {
		return nil, err
	}
	return reg, nil
}

func runGCPCommand(args []string, in io.Reader, out, stderr io.Writer) int {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--help" || args[0] == "-h")) {
		fmt.Fprint(out, gcpUsage)
		return 0
	}
	usage := func() int { fmt.Fprint(stderr, gcpUsage); return 2 }
	h := gcpCallHost{}
	for len(args) != 0 && strings.HasPrefix(args[0], "--") && !invoke.IsInvocation(args) {
		switch args[0] {
		case "--live":
			h.live = true
		case "--allow-mutations":
			h.allow = true
		case "--dry-run":
			h.dry = true
		case "--lmcode-schema":
			if len(args) > 2 || (len(args) == 2 && args[1] != "--json") {
				return usage()
			}
			if _, err := out.Write(schema.Operations); err != nil {
				return 1
			}
			return 0
		case "--lmcode-signatures":
			withoutStd := len(args) == 2 && args[1] == "--without-std"
			if len(args) != 1 && !withoutStd {
				return usage()
			}
			reg, err := gcpRegistry(h, withoutStd)
			if err != nil {
				return 1
			}
			signatures := reg.Signatures()
			if withoutStd {
				signatures = reg.HostSignatures()
			}
			for _, sig := range signatures {
				fmt.Fprintln(out, sig)
			}
			return 0
		default:
			return usage()
		}
		args = args[1:]
	}
	if len(args) > 0 && invoke.IsInvocation(args) {
		return runGCPLmcode(args, out, h)
	}
	encoder := json.NewEncoder(out)
	if len(args) == 1 && args[0] == "services" {
		if encoder.Encode(operations.Services()) != nil {
			return 1
		}
		return 0
	}
	if len(args) == 3 && args[0] == "describe" {
		if desc, ok := operations.Describe(args[1], args[2]); ok && encoder.Encode(desc) == nil {
			return 0
		}
		fmt.Fprintln(stderr, "error: unknown Google operation or could not write description")
		return 1
	}
	if len(args) < 4 || len(args) > 5 || args[0] != "call" {
		return usage()
	}
	params, opts := args[3], "{}"
	if params == "-" {
		raw, err := io.ReadAll(io.LimitReader(in, operations.InputLimit+1))
		if err != nil || len(raw) > operations.InputLimit {
			fmt.Fprintln(stderr, "error: could not read params (2 MiB limit)")
			return 2
		}
		params = string(raw)
	}
	if len(args) == 5 {
		opts = args[4]
	}
	result := operations.Execute(context.Background(), h.live, h.allow, h.dry, args[1], args[2], params, opts)
	if encoder.Encode(result) != nil || !result.OK {
		return 1
	}
	return 0
}

func runGCPLmcode(args []string, out io.Writer, h gcpCallHost) int {
	if _, err := membudget.InitFromEnv(); err != nil {
		return invoke.Failure("cli", err)
	}
	inv, err := invoke.ParseArgs(args)
	if err != nil {
		return invoke.Failure("cli", err)
	}
	h.dry = h.dry || inv.Dry
	reg, err := gcpRegistry(h, false)
	if err != nil {
		return invoke.Failure("app", lmcode.NewError(lmcode.APP_FAIL, err.Error()))
	}
	contract, err := lmcode.ResultContractFromSchema(schema.Operations)
	if err != nil {
		return invoke.Failure("load", err)
	}
	ctx := lmcode.NewContext()
	ctx.Set("gcp", &h)
	r := invoke.Runner{Results: inv.Results, Registry: reg, Schema: schema.Operations, Contract: contract,
		Context: ctx, Order: inv.Order, Builder: inv.Builder, Dry: h.dry, Out: out,
		Hooks: invoke.Hooks{BeforeRun: membudget.ResetRun, StartWatchdog: membudget.StartWatchdog}}
	return r.Execute()
}
