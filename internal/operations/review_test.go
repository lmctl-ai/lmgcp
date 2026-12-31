// SPDX-License-Identifier: MIT

package operations

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/auth"
)

func TestDiscoveryPatternsPreventCrossOperationDispatch(t *testing.T) {
	for _, svc := range catalog() {
		for name, op := range svc.Operations {
			for _, param := range op.Parameters {
				if _, err := regexp.Compile("^(?:" + param.Pattern + ")$"); err != nil {
					t.Fatalf("invalid discovery pattern for %s: %v", name, err)
				}
			}
		}
	}
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unsafe request reached loopback: %s", r.URL) })
	for _, test := range []struct{ service, method, params string }{
		{"monitoring", "projects.groups.get", `{"name":"projects/p/uptimeCheckConfigs/u"}`},
		{"iam", "roles.get", `{"name":"projects/p/serviceAccounts/a/keys/k"}`},
		{"iam", "roles.get", `{"name":"roles/a:other"}`},
		{"iam", "roles.get", `{"name":"roles/a%2Fother"}`},
		{"compute", "instances.get", `{"project":"p","zone":"a","instance":"bad!"}`},
	} {
		needCode(t, e.execute(t.Context(), true, true, false, test.service, test.method, test.params, `{}`), "invalid_params")
	}
}

func TestGoogleLogAndDomainScopedPaths(t *testing.T) {
	for _, test := range []struct{ service, method, params, verb, path string }{
		{"logging", "projects.logs.delete", `{"logName":"projects/p/logs/cloudaudit.googleapis.com%2Factivity"}`, "DELETE", "/v2/projects/p/logs/cloudaudit.googleapis.com%2Factivity"},
		{"compute", "instances.get", `{"project":"example.test:p","zone":"a","instance":"b"}`, "GET", "/compute/v1/projects/example.test:p/zones/a/instances/b"},
	} {
		t.Run(test.method, func(t *testing.T) {
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != test.verb || r.URL.EscapedPath() != test.path {
					t.Errorf("got %s %s, want %s %s", r.Method, r.URL.EscapedPath(), test.verb, test.path)
				}
				fmt.Fprint(w, `{}`)
			})
			if out := e.execute(t.Context(), true, true, false, test.service, test.method, test.params, `{}`); !out.OK {
				t.Fatalf("call not accepted: %+v", out.Error)
			}
		})
	}
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid log name reached loopback") })
	for _, suffix := range []string{`x%2F..`, `x%252Fsecret`, `x%2F.%2Fsecret`, `x%3Aaction`} {
		out := e.execute(t.Context(), true, true, false, "logging", "projects.logs.delete", `{"logName":"projects/p/logs/`+suffix+`"}`, `{}`)
		needCode(t, out, "invalid_params")
	}
}

func TestSensitiveFieldsWithheldWithoutBreakingInventory(t *testing.T) {
	for _, test := range []struct {
		service, method, params, data string
		fields                        []string
	}{
		{"compute", "interconnects.getMacsecConfig", `{"project":"p","interconnect":"i"}`, `{"preSharedKeys":[{"name":"keep","cak":"hidden-cak","ckn":"hidden-ckn"}]}`, []string{"cak", "ckn"}},
		{"compute", "instances.get", `{"project":"p","zone":"a","instance":"i"}`, `{"name":"keep","metadata":{"items":[{"key":"startup-script","value":"hidden-value"}]}}`, []string{"value"}},
		{"compute", "projects.get", `{"project":"p"}`, `{"name":"keep","commonInstanceMetadata":{"items":[{"key":"user-data","value":"hidden-value"}]}}`, []string{"value"}},
		{"compute", "instanceTemplates.list", `{"project":"p"}`, `{"items":[{"name":"keep","properties":{"metadata":{"items":[{"key":"freeform","value":"hidden-value"}]}}}]}`, []string{"value"}},
		{"compute", "instances.getSerialPortOutput", `{"project":"p","zone":"a","instance":"i"}`, `{"kind":"keep","contents":"hidden-console sk-ant-fixture"}`, []string{"contents"}},
		{"compute", "instances.getGuestAttributes", `{"project":"p","zone":"a","instance":"i"}`, `{"kind":"keep","variableValue":"hidden-direct","queryValue":{"items":[{"key":"x","value":"hidden-guest"}]}}`, []string{"variableValue", "value"}},
		{"compute", "instances.getScreenshot", `{"project":"p","zone":"a","instance":"i"}`, `{"kind":"keep","contents":"hidden-image"}`, []string{"contents"}},
		{"compute", "backendServices.list", `{"project":"p"}`, `{"items":[{"name":"keep","iap":{"oauth2ClientSecret":"hidden-oauth","enabled":true}}]}`, []string{"oauth2ClientSecret"}},
		{"iam", "projects.serviceAccounts.keys.list", `{"name":"projects/p/serviceAccounts/a@example.test"}`, `{"keys":[{"name":"keep","privateKeyData":"hidden-private-key"}]}`, []string{"privateKeyData"}},
		{"monitoring", "projects.notificationChannels.get", `{"name":"projects/p/notificationChannels/n"}`, `{"name":"keep","labels":{"auth_token":"hidden-auth","service_key":"hidden-service","opaque_label":"hidden-opaque"}}`, []string{"auth_token", "service_key", "opaque_label"}},
		{"monitoring", "projects.uptimeCheckConfigs.get", `{"name":"projects/p/uptimeCheckConfigs/u"}`, `{"name":"keep","httpCheck":{"headers":{"X-Api-Key":"hidden-api","X-Custom":"hidden-custom"}}}`, []string{"X-Api-Key", "X-Custom"}},
		{"logging", "entries.list", `{"body":{}}`, `{"entries":[{"insertId":"keep","textPayload":"echo sk-ant-fixture"}]}`, nil},
	} {
		t.Run(test.method, func(t *testing.T) {
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, test.data) })
			out := e.execute(t.Context(), true, false, false, test.service, test.method, test.params, `{}`)
			if !out.OK {
				t.Fatalf("useful read refused: %+v", out.Error)
			}
			raw, _ := json.Marshal(out.Data)
			if !strings.Contains(string(raw), `"keep"`) || strings.Contains(string(raw), "hidden-") || strings.Contains(string(raw), "sk-ant-fixture") {
				t.Fatalf("unexpected JSON %s", raw)
			}
			for _, field := range test.fields {
				if !strings.Contains(string(raw), "[WITHHELD: "+field+"]") {
					t.Fatalf("missing marker for %s in %s", field, raw)
				}
			}
		})
	}
}

// A Partner Interconnect pairing key lets its holder ask a partner for a connection to this network.
func TestAttachmentPairingKeyIsWithheld(t *testing.T) {
	for _, body := range []string{
		`{"name":"keep","pairingKey":"hidden-pairing-key/us-test1/1"}`,
		`{"items":[{"name":"keep","pairingKey":"hidden-pairing-key/us-test1/1"}]}`,
	} {
		e := fixture(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
		op, params := "interconnectAttachments.get", `{"region":"test-r","interconnectAttachment":"a"}`
		if strings.Contains(body, "items") {
			op, params = "interconnectAttachments.list", `{"region":"test-r"}`
		}
		out := e.execute(t.Context(), true, false, false, "compute", op, params, `{}`)
		b, _ := json.Marshal(out)
		if !out.OK || strings.Contains(string(b), "hidden-pairing-key") || !strings.Contains(string(b), "[WITHHELD: pairingKey]") || !strings.Contains(string(b), "keep") {
			t.Fatalf("pairing key not withheld: %s", b)
		}
	}
}

func TestPageTokensPreserved(t *testing.T) {
	const token = "ya29.looks-like-a-credential"
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if cursor := r.URL.Query().Get("pageToken"); cursor != "" {
			if cursor != token {
				t.Errorf("altered cursor sent: %q", cursor)
			}
			fmt.Fprint(w, `{"items":[2]}`)
		} else {
			fmt.Fprintf(w, `{"nextPageToken":%q,"items":[1]}`, token)
		}
	})
	one := e.execute(t.Context(), true, false, false, "compute", "instances.list", `{"zone":"test-a"}`, `{}`)
	if !one.OK || one.NextPage != token || one.Data.(map[string]any)["nextPageToken"] != token {
		t.Fatalf("altered result: %+v", one)
	}
	all := e.execute(t.Context(), true, false, false, "compute", "instances.list", `{"zone":"test-a"}`, `{"all_pages":true}`)
	if raw, _ := json.Marshal(all.Data); !all.OK || string(raw) != `{"items":[1,2]}` {
		t.Fatalf("bad pagination: %+v", all)
	}
}

func TestRetryRequestDeadlinePreservesLastHTTPError(t *testing.T) {
	for _, status := range []int{401, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("X-Goog-Request-Id", "real-reply")
					w.WriteHeader(status)
					fmt.Fprint(w, `{"error":{"errors":[{"reason":"googleReason"}]}}`)
					return
				}
				<-r.Context().Done()
			})
			out := e.execute(t.Context(), true, false, false, "compute", "instances.list", `{"zone":"test-a"}`, `{"timeout_seconds":1}`)
			if out.OK || out.Error.Status != status || out.Error.ProviderCode != "googleReason" || out.Error.RequestID != "real-reply" || out.Error.Code == "timeout" {
				t.Fatalf("lost actual Google response: %+v", out.Error)
			}
		})
	}
}

func TestAmbiguousUntokenedMutationSaysToReconcile(t *testing.T) {
	for _, mode := range []string{"timeout", "drop", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch mode {
				case "timeout":
					<-r.Context().Done()
				case "drop":
					panic(http.ErrAbortHandler)
				case "oversize":
					chunk := strings.Repeat("a", 1<<20)
					for range 17 {
						if _, err := io.WriteString(w, chunk); err != nil {
							break
						}
					}
				}
			})
			out := e.execute(t.Context(), true, true, false, "logging", "projects.logs.delete", `{"logName":"projects/p/logs/log"}`, `{"timeout_seconds":1}`)
			if out.OK || !out.Error.MayHaveApplied || !strings.Contains(out.Error.Message, "may have been applied, check before a retry") || calls.Load() != 1 {
				t.Fatalf("%d requests, ambiguity lost: %+v", calls.Load(), out.Error)
			}
		})
	}
}

type failingToken struct{ err error }

func (f failingToken) Token(context.Context) (*auth.Token, error) { return nil, f.err }

func TestCredentialDiagnostics(t *testing.T) {
	provider := &auth.Error{Response: &http.Response{StatusCode: 400, Header: http.Header{"X-Goog-Request-Id": []string{"auth-trace"}}},
		Body: []byte(`{"error":"invalid_grant","error_description":"expired sk-ant-fixture","refresh_token":"hidden-raw"}`)}
	wrapped := fmt.Errorf("could not read local provider setup: %w", provider)
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("failed auth reached API") })
	original := e.connect
	e.connect = func(origin string, live bool, env func(string) string) (*session, *failure) {
		s, code := original(origin, live, env)
		s.token = failingToken{wrapped}
		return s, code
	}
	out := e.execute(t.Context(), true, false, false, "compute", "instances.list", `{"zone":"test-a"}`, `{}`)
	needCode(t, out, "authentication_failed")
	for _, f := range []*failure{out.Error, credentialFailure("credentials_unavailable", "ADC could not load", wrapped)} {
		if f.Status != 400 || f.ProviderCode != "invalid_grant" || f.RequestID != "auth-trace" || !strings.Contains(f.Message, "expired") || strings.Contains(f.Message, "fixture") || strings.Contains(f.Message, "hidden-raw") {
			t.Fatalf("bad auth diagnostics: %+v", f)
		}
	}
}
