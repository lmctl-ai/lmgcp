// SPDX-License-Identifier: MIT

package operations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"github.com/lmctl-ai/lmgcp/internal/safety"
)

const (
	responseLimit = 16 << 20
	pagingLimit   = 64 << 20
	pageLimit     = 1000
)

type settings struct {
	DryRun         bool `json:"dry_run"`
	AllPages       bool `json:"all_pages"`
	Wait           bool `json:"wait"`
	TimeoutSeconds int  `json:"timeout_seconds"`
}

func decodeSettings(raw string, opts *settings) bool {
	if len(raw) > InputLimit {
		return false
	}
	fields, err := object(raw)
	if err != nil {
		return false
	}
	for key, value := range fields {
		var target any
		switch key {
		case "dry_run":
			target = &opts.DryRun
		case "all_pages":
			target = &opts.AllPages
		case "wait":
			target = &opts.Wait
		case "timeout_seconds":
			target = &opts.TimeoutSeconds
		default:
			return false
		}
		if bytes.Equal(value, []byte("null")) || json.Unmarshal(value, target) != nil {
			return false
		}
	}
	return true
}

type failure struct {
	Code           string `json:"code"`
	Status         int    `json:"status,omitempty"`
	ProviderCode   string `json:"provider_code,omitempty"`
	RequestID      string `json:"request_id,omitempty"`
	Message        string `json:"message,omitempty"`
	MayHaveApplied bool   `json:"may_have_applied,omitempty"`
}

type Result struct {
	OK        bool     `json:"ok"`
	Data      any      `json:"data"`
	Error     *failure `json:"error,omitempty"`
	NextPage  string   `json:"next_page,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
	Operation string   `json:"operation,omitempty"`
}

func reject(code, message string) Result {
	return Result{Error: &failure{Code: code, Message: safety.RedactSecrets(message)}}
}

type session struct {
	client     *http.Client
	origin     string
	token      auth.TokenProvider
	redactions map[string]fieldRule
	sensitive  sensitiveValues
}

type executor struct {
	getenv  func(string) string
	connect func(string, bool, func(string) string) (*session, *failure)
	pause   func(context.Context, time.Duration) error
}

func Execute(ctx context.Context, live, allow, dry bool, service, operation, params, options string) Result {
	e := executor{getenv: os.Getenv, connect: connect, pause: pause}
	return e.execute(ctx, live, allow, dry, service, operation, params, options)
}

func (e executor) execute(ctx context.Context, live, allow, dry bool, service, name, params, options string) Result {
	svc := catalog()[service]
	op, ok := svc.Operations[name]
	if !ok {
		return reject("unknown_operation", "use services or describe to find a Google operation")
	}
	if code := refusal(op); code != "" {
		return reject(code, "this operation is not available on the JSON surface")
	}
	var opts = settings{TimeoutSeconds: 120}
	if options == "" {
		options = "{}"
	}
	if !decodeSettings(options, &opts) || opts.TimeoutSeconds < 1 || opts.TimeoutSeconds > 3600 || (opts.Wait && opts.AllPages) {
		return reject("invalid_options", "expected dry_run, all_pages, wait and/or timeout_seconds (1–3600)")
	}
	if len(params) > InputLimit {
		return reject("invalid_params", "params exceeds 2 MiB")
	}
	r, err := bind(op, params, e.getenv("LMGCP_PROJECT"))
	if err != nil {
		return reject("invalid_params", err.Error())
	}
	read := readOnly(service, name, op)
	if !read && !(dry || opts.DryRun) {
		if !live {
			return reject("live_required", "mutations require --live and --allow-mutations")
		}
		if !allow {
			return reject("mutation_opt_in_required", "mutations require --allow-mutations")
		}
	}
	id := r.query.Get("requestId")
	if !read && supportsRequestID(op) && id == "" {
		return reject("request_id_required", "supply Google requestId and reuse it for retries of this action")
	}
	if id != "" && (!requestID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000") {
		return reject("invalid_request_id", "requestId must be a nonzero UUID")
	}
	if opts.AllPages && (!read || op.Pagination == "" || len(op.Collections) == 0) {
		return reject("pagination_unsupported", "operation has no supported read-only pager")
	}
	if op.Pagination != "" {
		if _, ok := r.cursor(op.Pagination); !ok {
			return reject("invalid_params", "pageToken must be a string")
		}
	}
	if opts.Wait && (!op.LongRunning || !hasWaiter(service, svc, r)) {
		return reject("wait_unsupported", "operation has no supported polling endpoint")
	}
	if dry || opts.DryRun {
		return Result{OK: true, DryRun: true}
	}
	client, problem := e.connect(svc.Origin, live, e.getenv)
	if problem != nil {
		return Result{Error: problem}
	}
	client.redactions = svc.Redactions
	client.sensitive = make(sensitiveValues)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(opts.TimeoutSeconds)*time.Second)
	defer cancel()
	var out Result
	if opts.AllPages {
		out = e.pages(ctx, client, op, r)
	} else {
		var reqID string
		out, reqID, _ = e.send(ctx, client, op, r, read, read || id != "")
		if out.OK && op.LongRunning {
			out = operationResult(service, out, reqID, client.sensitive, r.diagnosticNames())
			if !read && out.Error != nil && out.Error.Code == "invalid_operation_response" {
				markUncertain(out.Error)
			}
			if out.OK && opts.Wait {
				out = e.wait(ctx, client, service, svc, r, out)
			}
		}
	}
	return out
}

func connectMessage(code string) string {
	switch code {
	case "live_required":
		return "set --live to call Google, or use --dry-run to validate without credentials"
	case "invalid_endpoint":
		return "LMGCP_ENDPOINT must be a loopback HTTP origin and cannot be used with --live"
	case "sdk_debug_must_be_unset":
		return "unset GOOGLE_SDK_GO_LOGGING_LEVEL and GOOGLE_SDK_GO_EXPERIMENTAL_LOGGING"
	default:
		return "could not load Google Application Default Credentials; check GOOGLE_APPLICATION_CREDENTIALS"
	}
}

func connectFailure(code string) *failure { return reject(code, connectMessage(code)).Error }

func connect(origin string, live bool, getenv func(string) string) (*session, *failure) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // including in emulator mode: never send credentials to an ambient proxy
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if endpoint := getenv("LMGCP_ENDPOINT"); endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || live || u.Scheme != "http" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
			(u.Path != "" && u.Path != "/") || u.RawPath != "" {
			return nil, connectFailure("invalid_endpoint")
		}
		if u.Hostname() == "localhost" {
			// Do not resolve a caller-controlled hosts file for our loopback exception.
			u.Host = "127.0.0.1" + strings.TrimPrefix(u.Host, "localhost")
		}
		if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
			return nil, connectFailure("invalid_endpoint")
		}
		return &session{client: client, origin: strings.TrimSuffix(u.String(), "/")}, nil
	}
	if !live {
		return nil, connectFailure("live_required")
	}
	if getenv("GOOGLE_SDK_GO_LOGGING_LEVEL") != "" || getenv("GOOGLE_SDK_GO_EXPERIMENTAL_LOGGING") != "" {
		return nil, connectFailure("sdk_debug_must_be_unset")
	}
	creds, err := credentials.DetectDefault(&credentials.DetectOptions{Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"}})
	if err != nil {
		return nil, credentialFailure("credentials_unavailable", connectMessage("credentials_unavailable"), err)
	}
	return &session{client: client, origin: origin, token: creds}, nil
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e executor) send(ctx context.Context, s *session, op operation, r *request, read, retry bool) (Result, string, int) {
	var lastHTTP *failure
	uncertain := false
	for attempt := 0; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, id, size := s.sendOnce(attemptCtx, op, r, read)
		cancel()
		if out.OK {
			return out, id, size
		}
		uncertain = uncertain || out.Error.MayHaveApplied
		if out.Error.Status >= 400 {
			lastHTTP = out.Error
		}
		if !retry || attempt == 2 || !transient(out.Error) || e.pause(ctx, time.Second<<attempt) != nil {
			// A retry can time out without an HTTP status. Keep the earlier Google diagnosis.
			if out.Error.Status == 0 && lastHTTP != nil && (out.Error.Code == "timeout" || ctx.Err() != nil && out.Error.Code == "transport_error") {
				out.Error = lastHTTP
				id = lastHTTP.RequestID
			}
			if uncertain {
				markUncertain(out.Error)
			}
			return out, id, size
		}
	}
}

func (s *session) sendOnce(ctx context.Context, op operation, r *request, read bool) (Result, string, int) {
	mask := masker{graph: s.redactions, known: s.sensitive}
	var body io.Reader
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return reject("invalid_params", "cannot encode request body"), "", 0
		}
		var requestData any
		if json.Unmarshal(b, &requestData) == nil {
			mask.walk(requestData, s.redactions[op.Body], "", 0, true)
		}
		body = bytes.NewReader(b)
	}
	for field, values := range r.query {
		if secretField(field) {
			for _, value := range values {
				s.sensitive.collect(value)
			}
		}
	}
	address := s.origin + r.path
	if q := r.query.Encode(); q != "" {
		address += "?" + q
	}
	req, err := http.NewRequestWithContext(ctx, op.Method, address, body)
	if err != nil {
		return reject("invalid_params", "cannot build request"), "", 0
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var secret string
	if s.token != nil {
		token, err := s.token.Token(ctx)
		if err != nil || token == nil || token.Value == "" {
			problem := credentialFailure("authentication_failed", "could not get a Google access token", err)
			problem.Message = s.sensitive.withhold(problem.Message)
			return Result{Error: problem}, "", 0
		}
		secret = token.Value
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		out := transportFailure(err)
		if !read {
			markUncertain(out.Error)
		}
		return out, "", 0
	}
	defer resp.Body.Close()
	id := redact(providerRequestID(resp.Header), secret)
	b, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Even if reading the body races the deadline, the HTTP status is known.
		var wire struct{ Error googleError }
		if len(b) <= responseLimit {
			_ = json.Unmarshal(b, &wire)
			var details any
			if json.Unmarshal(b, &details) == nil {
				mask.walk(details, fieldRule{}, "", 0, true)
			}
		}
		out := googleFailure(resp.StatusCode, wire.Error, id, secret, s.sensitive, r.diagnosticNames())
		if !read && (resp.StatusCode == 408 || resp.StatusCode >= 500) && out.Error.Code != "out_of_capacity" {
			markUncertain(out.Error)
		}
		return out, id, len(b)
	}
	badBody := func(out Result) (Result, string, int) {
		if !read {
			markUncertain(out.Error)
		}
		out.Error.Status, out.Error.RequestID = resp.StatusCode, id
		return out, id, len(b)
	}
	if err != nil {
		return badBody(transportFailure(err))
	}
	if len(b) > responseLimit {
		return badBody(reject("response_too_large", "Google response exceeds 16 MiB"))
	}
	var data any
	if len(bytes.TrimSpace(b)) != 0 {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		if d.Decode(&data) != nil || d.Decode(new(any)) != io.EOF {
			return badBody(reject("invalid_response", "Google did not return a single JSON value"))
		}
	}
	out := Result{OK: true}
	if m, ok := data.(map[string]any); ok {
		if v, present := m["nextPageToken"]; present && v != nil {
			if out.NextPage, ok = v.(string); !ok {
				return badBody(reject("pagination_invalid_cursor", "nextPageToken is not a string"))
			}
			if secret != "" && strings.Contains(out.NextPage, secret) {
				return badBody(reject("pagination_invalid_cursor", "nextPageToken contains an authentication credential"))
			}
		}
	}
	mask.response, mask.secret = true, secret
	mask.walk(data, s.redactions[op.Response], "", 0, true)
	if m, ok := data.(map[string]any); len(s.sensitive) != 0 && ok && (m["error"] != nil || m["httpErrorMessage"] != nil || m["statusMessage"] != nil) {
		mask.messages = s.sensitive.matcher()
		mask.public = r.diagnosticNames()
	}
	out.Data = mask.walk(data, s.redactions[op.Response], "", 0, false)
	return out, id, len(b)
}

func transportFailure(err error) Result {
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()) {
		return reject("timeout", "Google request timed out")
	}
	if errors.Is(err, context.Canceled) {
		return reject("cancelled", "Google request cancelled")
	}
	return reject("transport_error", "Google response could not be read")
}
