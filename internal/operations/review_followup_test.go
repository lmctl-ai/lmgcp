// SPDX-License-Identifier: MIT

package operations

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestInventoryFieldsRemainVisible(t *testing.T) {
	e := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"labels":{"lmgcp_keep":"true","owner":"operator"},"metadata":{"fingerprint":"opaque-fingerprint","kind":"compute#metadata","items":[{"key":"startup-script","value":"opaque-secret"}]}}`)
	})
	out := e.execute(t.Context(), true, false, false, "compute", "instances.get", `{"zone":"test-a","instance":"vm"}`, `{}`)
	b, _ := json.Marshal(out.Data)
	want := `{"labels":{"lmgcp_keep":"true","owner":"operator"},"metadata":{"fingerprint":"opaque-fingerprint","items":[{"key":"startup-script","value":"[WITHHELD: value]"}],"kind":"compute#metadata"}}`
	if !out.OK || string(b) != want {
		t.Fatalf("bad inventory response: %s (%+v)", b, out.Error)
	}
}

func TestServiceDisabledAndShortEchoRemainReadable(t *testing.T) {
	const link = "https://console.developers.google.com/apis/api/compute.googleapis.com/overview?project=example-project"
	const diagnostic = "Compute Engine API (compute.googleapis.com) has not been used in project example-project, zone test-zone. Enable it by visiting " + link
	e := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
		fmt.Fprintf(w, `{"error":{"message":%q,"details":[{"reason":"SERVICE_DISABLED","metadata":{"service":"compute.googleapis.com","serviceTitle":"Compute Engine API","consumer":"projects/example-project","activationUrl":%q,"opaque":"hidden-value-more"}}]}}`, diagnostic+". Invalid value for field: hidden-valu…", link)
	})
	params := `{"project":"example-project","zone":"test-zone","instance":"vm","requestId":"` + id + `","body":{"items":[{"key":"short","value":"e"},{"key":"fixture-zone","value":"test-zone"}]}}`
	out := e.execute(t.Context(), true, true, false, "compute", "instances.setMetadata", params, `{}`)
	needCode(t, out, "permission_denied")
	if out.Error.ProviderCode != "SERVICE_DISABLED" || out.Error.Status != 403 || out.Error.Message != diagnostic+". Invalid value for field: [WITHHELD]…" {
		t.Fatalf("unreadable provider diagnostic: %+v", out.Error)
	}
}

func TestDiskAndRouterKeysStayOffOutput(t *testing.T) {
	for _, tt := range []struct {
		op, params, body string
		fields           []string
	}{
		{"instances.insert", `{"zone":"test-a","requestId":"` + id + `","body":%s}`, `{"disks":[{"diskEncryptionKey":{"rawKey":"sensitive-raw-key","rsaEncryptedKey":"sensitive-rsa-key"}}]}`, []string{"rawKey", "rsaEncryptedKey"}},
		{"routers.insert", `{"region":"test-r","requestId":"` + id + `","body":%s}`, `{"md5AuthenticationKeys":[{"name":"alpha","key":"sensitive-md5-key"}]}`, []string{"key"}},
	} {
		t.Run(tt.op, func(t *testing.T) {
			// Exercise read-shaped objects and mutations that echo the submitted body in a provider error.
			for _, fail := range []bool{false, true} {
				e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
					if fail {
						w.WriteHeader(400)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "Invalid input: " + tt.body}})
						return
					}
					fmt.Fprint(w, tt.body)
				})
				op, params := tt.op, fmt.Sprintf(tt.params, tt.body)
				if !fail {
					op, params = "instances.get", `{"zone":"test-a","instance":"vm"}`
					if tt.op == "routers.insert" {
						op, params = "routers.get", `{"region":"test-r","router":"r"}`
					}
				}
				out := e.execute(t.Context(), true, true, false, "compute", op, params, `{}`)
				b, _ := json.Marshal(out)
				if out.OK == fail || strings.Contains(string(b), "sensitive-") {
					t.Fatalf("credential leaked or wrong status: %s", b)
				}
				for _, field := range tt.fields {
					if !fail && !strings.Contains(string(b), "[WITHHELD: "+field+"]") {
						t.Fatalf("missing marker for %s: %s", field, b)
					}
				}
			}
		})
	}
}

func TestMonitoringDomainScopedParentAndName(t *testing.T) {
	for _, tt := range []struct{ op, params, tail string }{
		{"projects.uptimeCheckConfigs.list", `{"parent":"projects/example.com:project"}`, "/uptimeCheckConfigs"},
		{"projects.metricDescriptors.list", `{"name":"projects/example.com:project"}`, "/metricDescriptors"},
	} {
		e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/projects/example.com:project"+tt.tail {
				t.Errorf("wrong Monitoring path: %s", r.URL.Path)
			}
			fmt.Fprint(w, `{}`)
		})
		if out := e.execute(t.Context(), true, false, false, "monitoring", tt.op, tt.params, `{}`); !out.OK {
			t.Fatalf("domain-scoped project rejected: %+v", out.Error)
		}
	}
}
