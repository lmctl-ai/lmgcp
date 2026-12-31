// SPDX-License-Identifier: MIT

// Package operations exposes the pinned Google JSON APIs without linking additional SDK clients.
package operations

//go:generate python3 ../../scripts/gen-gcp-operations.py

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"sync"
)

//go:embed catalog.json.gz
var compressedCatalog []byte

type parameter struct {
	Location string   `json:"location"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
	Repeated bool     `json:"repeated,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
}

type operation struct {
	Method      string               `json:"method"`
	Path        string               `json:"path"`
	Parameters  map[string]parameter `json:"parameters,omitempty"`
	Body        string               `json:"body,omitempty"`
	Response    string               `json:"response,omitempty"`
	Pagination  string               `json:"pagination,omitempty"`
	Collections []string             `json:"collections,omitempty"`
	LongRunning bool                 `json:"long_running,omitempty"`
	Credential  bool                 `json:"credential_response,omitempty"`
	Media       bool                 `json:"media,omitempty"`
}

type service struct {
	Origin     string               `json:"origin"`
	Version    string               `json:"version"`
	Revision   string               `json:"revision"`
	Operations map[string]operation `json:"operations"`
	Redactions map[string]fieldRule `json:"redactions"`
}

var catalog = sync.OnceValue(func() map[string]service {
	r, err := gzip.NewReader(bytes.NewReader(compressedCatalog))
	if err != nil {
		panic(err) // an embedded build artifact, never input from a caller
	}
	defer r.Close()
	var d struct{ Services map[string]service }
	if err := json.NewDecoder(r).Decode(&d); err != nil {
		panic(err)
	}
	return d.Services
})

type ServiceInfo struct {
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Revision   string   `json:"revision"`
	Operations []string `json:"operations"`
}

func Services() []ServiceInfo {
	var out []ServiceInfo
	for name, svc := range catalog() {
		info := ServiceInfo{Name: name, Version: svc.Version, Revision: svc.Revision}
		for name, op := range svc.Operations {
			if refusal(op) == "" {
				info.Operations = append(info.Operations, name)
			}
		}
		slices.Sort(info.Operations)
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b ServiceInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func Describe(service, name string) (any, bool) {
	svc := catalog()[service]
	op, ok := svc.Operations[name]
	if !ok {
		return nil, false
	}
	return struct {
		operation
		Service   string `json:"service"`
		Operation string `json:"operation"`
		ReadOnly  bool   `json:"read_only"`
		RequestID bool   `json:"supports_request_id"`
		Refusal   string `json:"refusal,omitempty"`
	}{op, service, name, readOnly(service, name, op), supportsRequestID(op), refusal(op)}, true
}

func refusal(op operation) string {
	if op.Credential {
		return "credential_operation_refused"
	}
	if op.Media {
		return "media_operation_unsupported"
	}
	return ""
}

// Review exact POST exceptions against the API descriptions. Names such as
// compute.instances.simulateMaintenanceEvent do not imply read-only behavior.
var readPosts = map[string]bool{
	"compute.backendServices.getHealth":                        true,
	"compute.regionBackendServices.getHealth":                  true,
	"compute.instanceGroupManagers.listManagedInstances":       true,
	"compute.regionInstanceGroupManagers.listManagedInstances": true,
	"compute.instanceGroups.listInstances":                     true,
	"compute.regionInstanceGroups.listInstances":               true,
	"compute.projects.listXpnHosts":                            true,
	"cloudresourcemanager.projects.getIamPolicy":               true,
	"cloudresourcemanager.projects.testIamPermissions":         true,
	"cloudresourcemanager.folders.getIamPolicy":                true,
	"cloudresourcemanager.folders.testIamPermissions":          true,
	"cloudresourcemanager.organizations.getIamPolicy":          true,
	"cloudresourcemanager.organizations.testIamPermissions":    true,
	"iam.iamPolicies.queryAuditableServices":                   true,
	"iam.permissions.queryTestablePermissions":                 true,
	"iam.roles.queryGrantableRoles":                            true,
	"iam.projects.serviceAccounts.getIamPolicy":                true,
	"iam.projects.serviceAccounts.testIamPermissions":          true,
	"cloudbilling.billingAccounts.testIamPermissions":          true,
	"monitoring.projects.timeSeries.query":                     true,
	"logging.entries.list":                                     true,
}

func readOnly(service, name string, op operation) bool {
	return op.Method == "GET" || op.Method == "HEAD" || (op.Method == "POST" && readPosts[service+"."+name])
}

func supportsRequestID(op operation) bool { return op.Parameters["requestId"].Location == "query" }
