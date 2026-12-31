// SPDX-License-Identifier: MIT

package operations

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/auth"
	"github.com/lmctl-ai/lmgcp/internal/safety"
)

type googleError struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Details []struct {
		Reason string `json:"reason"`
	} `json:"details"`
	Errors []struct {
		Reason  string `json:"reason"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func googleFailure(status int, e googleError, id, secret string) Result {
	reason, message := "", e.Message
	for _, detail := range e.Details {
		reason = first(reason, detail.Reason)
	}
	for _, item := range e.Errors {
		reason = first(reason, item.Reason, item.Code)
		message = first(message, item.Message)
	}
	reason = first(reason, e.Status)
	if reason == "" && e.Code != 0 {
		reason = strconv.Itoa(e.Code)
	}
	code := "provider_error"
	switch {
	case strings.Contains(reason, "RESOURCE_POOL_EXHAUSTED"):
		code = "out_of_capacity"
	case status == 401:
		code = "authentication_failed"
	case status == 403:
		code = "permission_denied"
	case status == 429:
		code = "rate_limited"
	case status == 408 || status == 504:
		code = "timeout"
	}
	return Result{Error: &failure{Code: code, Status: status, ProviderCode: redact(reason, secret), RequestID: id, Message: redact(message, secret)}}
}

var oauthReason = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

// Do not print raw auth/ADC errors: they can include local file paths, token
// endpoint URLs and secrets. Extract only structured Google diagnostics.
func credentialFailure(code, message string, err error) *failure {
	out := reject(code, message).Error
	var a *auth.Error
	if !errors.As(err, &a) {
		return out
	}
	if a.Response != nil {
		out.Status = a.Response.StatusCode
		out.RequestID = providerRequestID(a.Response.Header)
	}
	var oauth struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(a.Body, &oauth) != nil {
		var wire struct{ Error googleError }
		if json.Unmarshal(a.Body, &wire) == nil {
			google := googleFailure(out.Status, wire.Error, out.RequestID, "").Error
			oauth.Error, oauth.Description = google.ProviderCode, google.Message
		} else if form, err := url.ParseQuery(string(a.Body)); err == nil {
			oauth.Error, oauth.Description = form.Get("error"), form.Get("error_description")
		}
	}
	if oauthReason.MatchString(oauth.Error) {
		out.ProviderCode = redact(oauth.Error, "")
		if oauth.Description != "" {
			out.Message = redact(oauth.Description, "")
		}
	}
	return out
}

func providerRequestID(h http.Header) string {
	return redact(first(h.Get("X-Goog-Request-Id"), h.Get("X-Request-Id"), h.Get("X-Guploader-Uploadid")), "")
}

func markUncertain(f *failure) {
	if f.MayHaveApplied {
		return
	}
	f.MayHaveApplied = true
	if f.Message != "" {
		f.Message += " — "
	}
	f.Message += "mutation may have been applied, check before a retry"
}

func transient(f *failure) bool {
	return f.Status == 401 || f.Status == 408 || f.Status == 429 || f.Status >= 500 ||
		f.Code == "out_of_capacity" || f.Code == "transport_error" || f.Code == "timeout"
}

func redact(text, secret string) string {
	if secret != "" {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return safety.RedactSecrets(text)
}

type fieldRule struct {
	Ref      string               `json:"ref"`
	Withhold bool                 `json:"withhold"`
	Fields   map[string]fieldRule `json:"fields"`
	Each     *fieldRule           `json:"each"`
}

func scrub(v any, secret string, graph map[string]fieldRule, rule fieldRule, field string) any {
	if rule.Ref != "" {
		rule = graph[rule.Ref]
	}
	if v != nil && (rule.Withhold || secretField(field)) {
		return "[WITHHELD: " + field + "]"
	}
	var each fieldRule
	if rule.Each != nil {
		each = *rule.Each
	}
	switch item := v.(type) {
	case string:
		// Cursors are protocol data, not prose: preserve the bytes used for the next request.
		if field == "nextPageToken" || field == "pageToken" {
			if secret != "" && strings.Contains(item, secret) {
				return "[WITHHELD: " + field + "]"
			}
			return item
		}
		return redact(item, secret)
	case []any:
		for i := range item {
			item[i] = scrub(item[i], secret, graph, each, field)
		}
	case map[string]any:
		out := make(map[string]any, len(item))
		for k, child := range item {
			childRule, ok := rule.Fields[k]
			if !ok {
				childRule = each
			}
			if field == "headers" { // also protect headers inside schema-less log payloads
				childRule.Withhold = true
			}
			name := redact(k, secret)
			out[name] = scrub(child, secret, graph, childRule, name)
		}
		return out
	}
	return v
}

var fieldSeparators = strings.NewReplacer("_", "", "-", "")

func secretField(field string) bool {
	name := fieldSeparators.Replace(strings.ToLower(field))
	switch name {
	case "accesstoken", "refreshtoken", "idtoken", "oauthtoken", "securitytoken", "token", "authorization",
		"password", "passworddata", "passwd", "privatekey", "privatekeyid", "privatekeydata", "clientsecret",
		"secretvalue", "sharedsecret", "oauth2clientsecret", "apikey", "verificationcode", "initialaccesstoken",
		"authtoken", "servicekey", "routingkey", "cak", "ckn":
		return true
	}
	return false
}

func (e executor) pages(ctx context.Context, s *session, op operation, r *request) Result {
	var all map[string]any
	cursor, _ := r.cursor(op.Pagination) // validated during binding
	seen := map[string]bool{cursor: true}
	sum := 0
	for range pageLimit {
		out, _, size := e.send(ctx, s, op, r, true, true)
		if !out.OK {
			return out
		}
		sum += size
		if sum > pagingLimit {
			return reject("pagination_limit", "combined pages exceed 64 MiB")
		}
		page, ok := out.Data.(map[string]any)
		if !ok {
			return reject("invalid_response", "expected a JSON object for a page")
		}
		if all == nil {
			all = page
		} else {
			for _, field := range op.Collections {
				if page[field] == nil {
					continue
				}
				combined, ok := mergeCollection(all[field], page[field])
				if !ok {
					return reject("pagination_conflict", "pages returned incompatible collection fields")
				}
				all[field] = combined
			}
		}
		if out.NextPage == "" {
			delete(all, "nextPageToken")
			return Result{OK: true, Data: all}
		}
		if seen[out.NextPage] {
			return reject("pagination_invalid_cursor", "Google repeated a page token")
		}
		seen[out.NextPage] = true
		r.next(op.Pagination, out.NextPage)
	}
	return reject("pagination_limit", "pagination exceeded 1000 pages")
}

// Compute aggregated lists return a map of scope -> collections. Preserve
// sibling scopes and merge lists within a repeated scope, without dropping data.
func mergeCollection(a, b any) (any, bool) {
	if a == nil || b == nil {
		if a == nil {
			return b, true
		}
		return a, true
	}
	switch x := a.(type) {
	case []any:
		y, ok := b.([]any)
		return append(x, y...), ok
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return nil, false
		}
		for k, v := range y {
			merged, ok := mergeCollection(x[k], v)
			if !ok {
				return nil, false
			}
			x[k] = merged
		}
		return x, true
	default:
		return x, reflect.DeepEqual(a, b)
	}
}

func number(v any) int {
	if n, ok := v.(json.Number); ok {
		value, _ := strconv.Atoi(n.String())
		return value
	}
	return 0
}

func text(v any) string { s, _ := v.(string); return s }

func operationResult(service string, out Result, id string) Result {
	m, ok := out.Data.(map[string]any)
	if !ok || text(m["name"]) == "" {
		return reject("invalid_operation_response", "Google did not return an operation name")
	}
	out.Operation = text(m["name"])
	status := number(m["httpErrorStatusCode"])
	rawErr, hasError := m["error"].(map[string]any)
	if service == "compute" && status == 0 {
		if entries, ok := rawErr["errors"].([]any); !ok || len(entries) == 0 {
			return out
		}
	} else if !hasError && status == 0 {
		return out
	}
	var e googleError
	b, _ := json.Marshal(rawErr)
	_ = json.Unmarshal(b, &e)
	e.Message = first(e.Message, text(m["httpErrorMessage"]))
	failure := googleFailure(status, e, id, "")
	failure.Data, failure.Operation = out.Data, out.Operation
	return failure
}

func operationDone(service string, out Result) bool {
	m, ok := out.Data.(map[string]any)
	if !ok {
		return false
	}
	if service == "compute" {
		return text(m["status"]) == "DONE"
	}
	done, _ := m["done"].(bool)
	return done
}

func namedWaiter(svc service, resource string) (operation, bool) {
	for _, name := range slices.Sorted(maps.Keys(svc.Operations)) {
		op := svc.Operations[name]
		if (name == "operations.get" || strings.HasSuffix(name, ".operations.get")) && op.Method == "GET" &&
			len(op.Parameters) == 1 && op.Parameters["name"].Location == "path" && refusal(op) == "" &&
			(resource == "" || matchesPattern(op.Parameters["name"].Pattern, resource)) {
			return op, true
		}
	}
	return operation{}, false
}

func hasWaiter(service string, svc service, r *request) bool {
	if service == "compute" {
		return r.paths["project"] != ""
	}
	_, ok := namedWaiter(svc, "")
	return ok
}

func waiter(service string, svc service, original *request, out Result) (operation, *request) {
	params := map[string]string{}
	var op operation
	if service == "compute" {
		params["project"] = original.paths["project"]
		params["operation"] = out.Operation
		m, _ := out.Data.(map[string]any)
		var name = "globalOperations.get"
		if zone := first(original.paths["zone"], lastSegment(text(m["zone"]))); zone != "" {
			params["zone"], name = zone, "zoneOperations.get"
		} else if region := first(original.paths["region"], lastSegment(text(m["region"]))); region != "" {
			params["region"], name = region, "regionOperations.get"
		}
		op = svc.Operations[name]
	} else {
		resource, id, ok := strings.Cut(out.Operation, "operations/")
		if !ok || (resource != "" && !strings.HasSuffix(resource, "/")) || !segment.MatchString(id) || id == "." || id == ".." {
			return operation{}, nil
		}
		params["name"] = out.Operation
		op, _ = namedWaiter(svc, out.Operation)
	}
	if op.Method != "GET" {
		return operation{}, nil
	}
	body, _ := json.Marshal(params)
	r, _ := bind(op, string(body), "")
	return op, r
}

func lastSegment(s string) string { return s[strings.LastIndex(s, "/")+1:] }

func (e executor) wait(ctx context.Context, s *session, service string, svc service, original *request, out Result) Result {
	if operationDone(service, out) {
		return out
	}
	op, r := waiter(service, svc, original, out)
	if r == nil {
		failure := reject("invalid_operation_response", "Google did not return a pollable operation name")
		failure.Data, failure.Operation = out.Data, out.Operation
		return failure
	}
	for {
		if err := e.pause(ctx, time.Second); err != nil {
			failure := transportFailure(err)
			failure.Data, failure.Operation = out.Data, out.Operation
			return failure
		}
		next, id, _ := e.send(ctx, s, op, r, true, true)
		if next.OK {
			next = operationResult(service, next, id)
			if next.Operation != out.Operation {
				next = reject("invalid_operation_response", "Google returned a different operation while polling")
			}
		}
		if next.Operation == "" {
			next.Data, next.Operation = out.Data, out.Operation
		}
		if !next.OK || operationDone(service, next) {
			return next
		}
		out = next
	}
}
