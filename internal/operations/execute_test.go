// SPDX-License-Identifier: MIT

package operations

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth"
)

const (
	id     = "12345678-1234-4234-8234-123456789abc"
	insert = `{"zone":"test-a","requestId":"` + id + `","body":{"name":"example"}}`
)

func fixture(t *testing.T, serve http.HandlerFunc) executor {
	t.Helper()
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	return executor{
		getenv: func(key string) string {
			if key == "LMGCP_PROJECT" {
				return "example"
			}
			return ""
		},
		connect: func(_ string, _ bool, _ func(string) string) (*session, string) {
			c := srv.Client()
			c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			return &session{client: c, origin: srv.URL}, ""
		},
		pause: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
}

func needCode(t *testing.T, out Result, code string) {
	t.Helper()
	if out.OK || out.Error == nil || out.Error.Code != code {
		t.Fatalf("want %s, got %+v", code, out)
	}
}

func TestCatalogDryAndSafety(t *testing.T) {
	if len(Services()) != 8 {
		t.Fatal("services missing")
	}
	for _, svc := range Services() {
		if len(svc.Operations) == 0 {
			t.Fatal(svc.Name)
		}
	}
	for full := range readPosts {
		service, name, _ := strings.Cut(full, ".")
		if op := catalog()[service].Operations[name]; op.Method != "POST" || refusal(op) != "" {
			t.Fatalf("stale POST exception: %s", full)
		}
	}
	e := executor{getenv: func(k string) string { return "example" }, connect: func(string, bool, func(string) string) (*session, string) {
		t.Fatal("connected before permission and validation checks")
		return nil, ""
	}}
	call := func(live, allow, dry bool, svc, name, params, opts string) Result {
		return e.execute(t.Context(), live, allow, dry, svc, name, params, opts)
	}
	if out := call(false, false, true, "compute", "instances.insert", insert, "{}"); !out.OK || !out.DryRun {
		t.Fatalf("dry not accepted: %+v", out)
	}
	needCode(t, call(false, true, false, "compute", "instances.insert", insert, "{}"), "live_required")
	needCode(t, call(true, false, false, "compute", "instances.insert", insert, "{}"), "mutation_opt_in_required")
	needCode(t, call(true, false, false, "compute", "instances.simulateMaintenanceEvent", `{"zone":"test-a","instance":"vm"}`, "{}"), "mutation_opt_in_required")
	needCode(t, call(true, true, false, "compute", "instances.insert", `{"zone":"test-a","body":{}}`, "{}"), "request_id_required")
	needCode(t, call(true, true, true, "compute", "instances.insert", strings.ReplaceAll(insert, id, "00000000-0000-0000-0000-000000000000"), "{}"), "invalid_request_id")
	needCode(t, call(false, false, true, "compute", "nope", `{}`, "{}"), "unknown_operation")
	for _, opts := range []string{`{"timeout_seconds":0}`, `{"wait":null}`, `{"all_pages":true,"all_pages":false}`, `{"unknown":42}`} {
		needCode(t, call(false, false, false, "compute", "instances.list", `{"zone":"test-a"}`, opts), "invalid_options")
	}
	needCode(t, call(false, false, true, "compute", "instances.list", `{"zone":"test-a"}`, `{"wait":true}`), "wait_unsupported")
	for _, params := range []string{
		`{"project":"example"}`, `{"zone":"test-a","zone":"other"}`, `{"zone":null}`, `{"zone":26}`, `{"zone":"../bad"}`,
		`{"zone":"%2f"}`, `{"zone":"test-a","maxResults":1.2}`, `{"zone":"test-a","key":"not-a-key"}`, `{"zone":"test-a"} {}`,
	} {
		needCode(t, call(false, false, true, "compute", "instances.list", params, `{}`), "invalid_params")
	}
	needCode(t, call(false, false, true, "serviceusage", "services.get", `{"name":"projects/example/../read"}`, "{}"), "invalid_params")
	for _, full := range []string{"iam.projects.serviceAccounts.keys.create", "iam.projects.serviceAccounts.keys.get",
		"iam.projects.serviceAccounts.signBlob", "iam.projects.serviceAccounts.signJwt", "iam.locations.workforcePools.providers.scimTenants.tokens.create",
		"iam.projects.locations.oauthClients.credentials.create", "monitoring.projects.notificationChannels.getVerificationCode"} {
		svc, name, _ := strings.Cut(full, ".")
		needCode(t, call(true, true, true, svc, name, `{}`, "{}"), "credential_operation_refused")
	}
}

func TestQueryAndBodyPages(t *testing.T) {
	for _, body := range []bool{false, true} {
		t.Run(fmt.Sprint(body), func(t *testing.T) {
			var cursors []string
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				var token, field string
				if body {
					if r.Method != "POST" || r.URL.Path != "/v2/entries:list" {
						t.Error(r.URL.Path)
					}
					var b map[string]any
					if json.NewDecoder(r.Body).Decode(&b) != nil || b["filter"] != "severity=ERROR" {
						t.Error(b)
					}
					token, field = text(b["pageToken"]), "entries"
				} else {
					if r.Method != "GET" || r.URL.Path != "/compute/v1/projects/example/zones/test-a/instances" || r.URL.Query().Get("maxResults") != "1" {
						t.Error(r.URL)
					}
					token, field = r.URL.Query().Get("pageToken"), "items"
				}
				cursors = append(cursors, token)
				if token == "initial" {
					fmt.Fprintf(w, `{"nextPageToken":"two","kind":"list","%s":[1]}`, field)
				} else {
					fmt.Fprintf(w, `{"%s":[2]}`, field)
				}
			})
			svc, name, params, field := "compute", "instances.list", `{"zone":"test-a","pageToken":"initial","maxResults":1}`, "items"
			if body {
				svc, name, params, field = "logging", "entries.list", `{"body":{"filter":"severity=ERROR","pageToken":"initial"}}`, "entries"
			}
			out := e.execute(t.Context(), true, false, false, svc, name, params, `{"all_pages":true}`)
			raw, _ := json.Marshal(out.Data)
			if !out.OK || out.NextPage != "" || string(raw) != fmt.Sprintf(`{"%s":[1,2],"kind":"list"}`, field) || !slices.Equal(cursors, []string{"initial", "two"}) {
				t.Fatalf("out=%+v data=%s cursors=%v", out, raw, cursors)
			}
			one := e.execute(t.Context(), true, false, false, svc, name, params, `{}`)
			if !one.OK || one.NextPage != "two" {
				t.Fatalf("single page: %+v", one)
			}
		})
	}
}

func TestRepeatedInitialBodyCursorDoesNotCallAgain(t *testing.T) {
	calls := 0
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"nextPageToken":"initial"}`)
	})
	out := e.execute(t.Context(), true, false, false, "logging", "entries.list", `{"body":{"pageToken":"initial"}}`, `{"all_pages":true}`)
	needCode(t, out, "pagination_invalid_cursor")
	if calls != 1 {
		t.Fatalf("sent %d requests for the same cursor", calls)
	}
}

func TestAggregateAndRepeatedToken(t *testing.T) {
	loop := false
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageToken") == "" {
			fmt.Fprint(w, `{"nextPageToken":"next","items":{"zones/test-a":{"instances":[1]}},"unreachables":["first"]}`)
		} else if loop {
			fmt.Fprint(w, `{"nextPageToken":"next"}`)
		} else {
			fmt.Fprint(w, `{"items":{"zones/test-a":{"instances":[2]},"zones/test-b":{"instances":[3]}},"unreachables":["second"]}`)
		}
	})
	call := func() Result {
		return e.execute(t.Context(), true, false, false, "compute", "instances.aggregatedList", `{}`, `{"all_pages":true}`)
	}
	out := call()
	b, _ := json.Marshal(out.Data)
	if !out.OK || string(b) != `{"items":{"zones/test-a":{"instances":[1,2]},"zones/test-b":{"instances":[3]}},"unreachables":["first","second"]}` {
		t.Fatalf("bad aggregation: %+v %s", out, b)
	}
	loop = true
	needCode(t, call(), "pagination_invalid_cursor")
}

func TestRetryUsesOriginalIDAndPreservesGoogleReason(t *testing.T) {
	var calls int
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("requestId") != id {
			t.Error("requestId was lost")
		}
		var b map[string]string
		if json.NewDecoder(r.Body).Decode(&b) != nil || b["name"] != "example" {
			t.Error("body was lost")
		}
		if calls == 1 {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("X-Goog-Request-Id", "trace-1")
		w.WriteHeader(503)
		fmt.Fprint(w, `{"error":{"status":"UNAVAILABLE","message":"token ya29.fixture-secret and password=fixture","errors":[{"reason":"ZONE_RESOURCE_POOL_EXHAUSTED"}]}}`)
	})
	out := e.execute(t.Context(), true, true, false, "compute", "instances.insert", insert, `{}`)
	needCode(t, out, "out_of_capacity")
	if calls != 3 || out.Error.Status != 503 || out.Error.ProviderCode != "ZONE_RESOURCE_POOL_EXHAUSTED" || out.Error.RequestID != "trace-1" || strings.Contains(out.Error.Message, "fixture") {
		t.Fatalf("bad result after %d calls: %+v", calls, out.Error)
	}
}

func TestNeverRetryUnsafeMutationAndKeepRealAuthStatus(t *testing.T) {
	var calls int
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":{"status":"UNAUTHENTICATED","message":"denied"}}`)
	})
	out := e.execute(t.Context(), true, true, false, "serviceusage", "services.enable", `{"name":"projects/example/services/compute.googleapis.com","body":{}}`, `{}`)
	needCode(t, out, "authentication_failed")
	if calls != 1 {
		t.Fatal(calls)
	}
	e.pause = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
	out = e.execute(t.Context(), true, false, false, "compute", "instances.list", `{"zone":"test-a"}`, `{}`)
	needCode(t, out, "authentication_failed")
	if calls != 2 || out.Error.Status != 401 || out.Error.ProviderCode != "UNAUTHENTICATED" {
		t.Fatalf("lost auth reason: %+v", out.Error)
	}
}

func TestWaitComputeScopes(t *testing.T) {
	for _, tt := range []struct{ name, params, scope string }{
		{"instances.insert", insert, "zones/test-a"},
		{"regionDisks.insert", `{"region":"test-r","requestId":"` + id + `","body":{}}`, "regions/test-r"},
		{"networks.insert", `{"requestId":"` + id + `","body":{}}`, "global"},
	} {
		t.Run(tt.scope, func(t *testing.T) {
			var polls int
			e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					fmt.Fprint(w, `{"name":"op-1","status":"PENDING","selfLink":"https://invalid.example/do-not-follow"}`)
					return
				}
				want := "/compute/v1/projects/example/" + tt.scope + "/operations/op-1"
				if r.Method != "GET" || r.URL.Path != want {
					t.Errorf("want %s, got %s", want, r.URL.Path)
				}
				polls++
				if polls == 1 {
					fmt.Fprint(w, `{"name":"op-1","status":"RUNNING"}`)
					return
				}
				fmt.Fprint(w, `{"name":"op-1","status":"DONE","httpErrorStatusCode":403,"error":{"errors":[{"code":"SERVICE_DISABLED","message":"check API enablement"}]}}`)
			})
			out := e.execute(t.Context(), true, true, false, "compute", tt.name, tt.params, `{"wait":true}`)
			needCode(t, out, "permission_denied")
			if out.Operation != "op-1" || out.Error.ProviderCode != "SERVICE_DISABLED" || out.Data == nil || polls != 2 {
				t.Fatalf("lost operation or error: %+v", out)
			}
		})
	}
}

func TestWaitNamedOperationAndTimeout(t *testing.T) {
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			fmt.Fprint(w, `{"name":"operations/op-2"}`)
			return
		}
		if r.URL.Path != "/v1/operations/op-2" {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, `{"name":"operations/op-2","done":true,"response":{"id":42}}`)
	})
	call := func() Result {
		return e.execute(t.Context(), true, true, false, "serviceusage", "services.enable", `{"name":"projects/example/services/compute.googleapis.com","body":{}}`, `{"wait":true}`)
	}
	if out := call(); !out.OK || out.Operation != "operations/op-2" {
		t.Fatalf("wait failed: %+v", out)
	}
	e.pause = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
	out := call()
	needCode(t, out, "timeout")
	if out.Operation != "operations/op-2" || out.Data == nil {
		t.Fatal("resume information lost")
	}
}

func TestLoopbackNoRedirectOrLiveOverride(t *testing.T) {
	var crossed bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { crossed = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	t.Setenv("LMGCP_ENDPOINT", srv.URL)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "absent-for-test")
	t.Setenv("LMGCP_LIVE", "1") // legacy opt-in is not an opt-in for this command
	params := `{"project":"example","zone":"test-a"}`
	out := Execute(t.Context(), false, false, false, "compute", "instances.list", params, "{}")
	needCode(t, out, "provider_error")
	if out.Error.Status != 307 || crossed {
		t.Fatal("redirect followed")
	}
	needCode(t, Execute(t.Context(), true, false, false, "compute", "instances.list", params, "{}"), "invalid_endpoint")
	t.Setenv("LMGCP_ENDPOINT", "")
	needCode(t, Execute(t.Context(), false, false, false, "compute", "instances.list", params, "{}"), "live_required")
	if out := Execute(t.Context(), true, false, true, "compute", "instances.list", params, "{}"); !out.OK || !out.DryRun {
		t.Fatal("dry tried ADC")
	}
}

type testToken struct{}

func (testToken) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: "fake-opaque-bearer"}, nil
}

func TestResponseRedaction(t *testing.T) {
	e := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-opaque-bearer" {
			t.Error("missing test authorization")
		}
		fmt.Fprint(w, `{"labels":{"access_token":"sensitive-value"},"notes":"fake-opaque-bearer ya29.other-fixture"}`)
	})
	original := e.connect
	e.connect = func(origin string, live bool, env func(string) string) (*session, string) {
		s, code := original(origin, live, env)
		s.token = testToken{}
		return s, code
	}
	out := e.execute(t.Context(), true, false, false, "compute", "instances.list", `{"zone":"test-a"}`, `{}`)
	p, _ := json.Marshal(out)
	if !out.OK || strings.Contains(string(p), "fixture") || strings.Contains(string(p), "fake-opaque-bearer") || strings.Contains(string(p), "sensitive-value") {
		t.Fatalf("unredacted result: %s", p)
	}
}
