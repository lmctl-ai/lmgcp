// SPDX-License-Identifier: MIT

package operations

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestInstanceSettingsMetadataMapIsWithheld(t *testing.T) {
	e := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"name":"keep","metadata":{"items":{"startup-script":"hide-this-script","new-user-key":"hide-this-too"}}}`)
	})
	out := e.execute(t.Context(), true, false, false, "compute", "instanceSettings.get", `{"project":"p","zone":"a"}`, `{}`)
	data, _ := json.Marshal(out.Data)
	want := `{"metadata":{"items":{"new-user-key":"[WITHHELD: new-user-key]","startup-script":"[WITHHELD: startup-script]"}},"name":"keep"}`
	if !out.OK || string(data) != want {
		t.Fatalf("instance settings: %s (%+v)", data, out.Error)
	}
}

func TestOnlyOuterNextPageTokenIsACursor(t *testing.T) {
	const cursor = "ya29.looks-sensitive"
	e := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"nextPageToken":%q,"pageToken":"withhold-top-page-token","entries":[{"jsonPayload":{"nextPageToken":%q,"pageToken":"withhold-nested-page-token"}}]}`, cursor, cursor)
	})
	out := e.execute(t.Context(), true, false, false, "logging", "entries.list", `{"body":{}}`, `{}`)
	data, _ := json.Marshal(out.Data)
	want := `{"entries":[{"jsonPayload":{"nextPageToken":"[WITHHELD: nextPageToken]","pageToken":"[WITHHELD: pageToken]"}}],"nextPageToken":"ya29.looks-sensitive","pageToken":"[WITHHELD: pageToken]"}`
	if !out.OK || out.NextPage != cursor || string(data) != want {
		t.Fatalf("next_page=%q data=%s (%+v)", out.NextPage, data, out.Error)
	}
}

func TestProviderErrorsWithholdRequestAndResponseValues(t *testing.T) {
	for _, mode := range []string{"http error", "operation error", "headers"} {
		t.Run(mode, func(t *testing.T) {
			const requestSecret = "opaque-request-value\nquoted"
			const responseSecret = "opaque-response-value"
			quoted, _ := json.Marshal(requestSecret)
			message := fmt.Sprintf("rejecting input %s as %s: %s", requestSecret, quoted, responseSecret)
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				want := map[string]any{"metadata": map[string]any{"items": map[string]any{"startup-script": requestSecret}}}
				if mode == "headers" {
					want = map[string]any{"httpCheck": map[string]any{"headers": map[string]any{"X-Custom": requestSecret}}}
				}
				got, _ := json.Marshal(body)
				expected, _ := json.Marshal(want)
				if string(got) != string(expected) {
					t.Error("redaction changed the wire request")
				}
				w.Header().Set("X-Goog-Request-Id", "trace-withheld")
				rpc := map[string]any{"message": message, "details": []any{map[string]any{
					"reason": "SERVICE_DISABLED", "metadata": map[string]any{"opaque": responseSecret},
				}}}
				var response map[string]any
				if mode == "operation error" {
					rpc["errors"] = []any{map[string]any{"code": "SERVICE_DISABLED", "message": message, "errorDetails": []any{map[string]any{
						"errorInfo": map[string]any{"metadatas": map[string]any{"opaque": responseSecret}},
					}}}}
					response = map[string]any{"name": "operation", "status": "DONE", "httpErrorStatusCode": 403, "error": rpc}
				} else {
					w.WriteHeader(403)
					response = map[string]any{"error": rpc}
				}
				_ = json.NewEncoder(w).Encode(response)
			})
			svc, op := "compute", "instanceSettings.patch"
			params := fmt.Sprintf(`{"project":"p","zone":"a","requestId":%q,"body":{"metadata":{"items":{"startup-script":%s}}}}`, id, quoted)
			if mode == "headers" {
				svc, op = "monitoring", "projects.uptimeCheckConfigs.create"
				params = `{"parent":"projects/p","body":{"httpCheck":{"headers":{"X-Custom":` + string(quoted) + `}}}}`
			}
			out := e.execute(t.Context(), true, true, false, svc, op, params, `{}`)
			needCode(t, out, "permission_denied")
			if out.Error.Status != 403 || out.Error.ProviderCode != "SERVICE_DISABLED" || out.Error.RequestID != "trace-withheld" {
				t.Fatalf("lost diagnosis: %+v", out.Error)
			}
			data, _ := json.Marshal(out)
			if strings.Contains(string(data), "opaque-request-value") || strings.Contains(string(data), responseSecret) || !strings.Contains(out.Error.Message, "[WITHHELD]") {
				t.Fatalf("provider echoed a secret: %s", data)
			}
		})
	}
}

func TestMonitoringDomainScopedProject(t *testing.T) {
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v3/projects/example.com:project/metricDescriptors" || r.URL.EscapedPath() != "/v3/projects/example.com%3Aproject/metricDescriptors" {
			t.Errorf("wrong route: %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `{"metricDescriptors":[]}`)
	})
	out := e.execute(t.Context(), true, false, false, "monitoring", "projects.metricDescriptors.list", `{"name":"projects/example.com:project"}`, `{}`)
	if !out.OK {
		t.Fatalf("domain-scoped project rejected: %+v", out.Error)
	}
}
