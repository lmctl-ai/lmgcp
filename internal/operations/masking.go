// SPDX-License-Identifier: MIT

package operations

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

type fieldRule struct {
	Ref      string               `json:"ref"`
	Withhold bool                 `json:"withhold"`
	Fields   map[string]fieldRule `json:"fields"`
	Each     *fieldRule           `json:"each"`
}

var fieldSeparators = strings.NewReplacer("_", "", "-", "")

func fieldName(field string) string { return fieldSeparators.Replace(strings.ToLower(field)) }

func secretField(field string) bool {
	switch fieldName(field) {
	case "accesstoken", "refreshtoken", "idtoken", "oauthtoken", "securitytoken", "token", "authorization",
		"password", "passworddata", "passwd", "privatekey", "privatekeyid", "privatekeydata", "clientsecret",
		"secretvalue", "sharedsecret", "oauth2clientsecret", "apikey", "verificationcode", "initialaccesstoken",
		"authtoken", "servicekey", "routingkey", "cak", "ckn", "pagetoken", "nextpagetoken",
		"credential", "credentials", "secretaccesskey", "presharedkey":
		return true
	}
	return false
}

// Keep these values only for the current API invocation, including its retries
// and waiter. Never copy them back into the response or mutate the wire body.
type sensitiveValues map[string]struct{}

func (s sensitiveValues) collect(v any) {
	switch item := v.(type) {
	case string:
		if item != "" {
			s[item] = struct{}{}
		}
	case []any:
		for _, child := range item {
			s.collect(child)
		}
	case map[string]any:
		for _, child := range item {
			s.collect(child)
		}
	}
}

func (s sensitiveValues) withhold(message string) string {
	if len(s) == 0 || message == "" {
		return message
	}
	return s.replacer().Replace(message)
}

func (s sensitiveValues) replacer() *strings.Replacer {
	values := make([]string, 0, len(s))
	for value := range maps.Keys(s) {
		// Google can quote a value verbatim or repeat the JSON-encoded request.
		values = append(values, value)
		var plain bytes.Buffer
		enc := json.NewEncoder(&plain)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(value)
		quoted, _ := json.Marshal(value)
		for _, escaped := range []string{strings.TrimSuffix(plain.String(), "\n"), string(quoted)} {
			if v := escaped[1 : len(escaped)-1]; v != value {
				values = append(values, v)
			}
		}
	}
	slices.SortFunc(values, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a) // do not replace a prefix and expose the rest
		}
		return strings.Compare(a, b)
	})
	var pairs []string
	for _, value := range slices.Compact(values) {
		pairs = append(pairs, value, "[WITHHELD]")
	}
	return strings.NewReplacer(pairs...)
}

type masker struct {
	graph    map[string]fieldRule
	known    sensitiveValues
	secret   string
	response bool
	messages *strings.Replacer
}

func (m masker) walk(v any, rule fieldRule, field string, depth int, collectOnly bool) any {
	if rule.Ref != "" {
		rule = m.graph[rule.Ref]
	}
	// Only the outer response's nextPageToken is a protocol cursor. The
	// caller validates it and checks that it is not the actual bearer token.
	if m.response && depth == 1 && field == "nextPageToken" {
		return v
	}
	if v != nil && (rule.Withhold || secretField(field)) {
		if collectOnly {
			m.known.collect(v)
			return v
		}
		return "[WITHHELD: " + field + "]"
	}
	var each fieldRule
	if rule.Each != nil {
		each = *rule.Each
	}
	switch item := v.(type) {
	case string:
		if collectOnly {
			return v
		}
		switch fieldName(field) {
		case "message", "statusmessage", "httperrormessage", "errordescription":
			if m.messages != nil {
				item = m.messages.Replace(item)
			}
		}
		return redact(item, m.secret)
	case []any:
		for i := range item {
			child := m.walk(item[i], each, field, depth+1, collectOnly)
			if !collectOnly {
				item[i] = child
			}
		}
	case map[string]any:
		var out map[string]any
		if !collectOnly {
			out = make(map[string]any, len(item))
		}
		for k, child := range item {
			childRule, ok := rule.Fields[k]
			if !ok {
				childRule = each
				if rule.Each == nil {
					childRule = inferredField(field, k, child)
				}
			}
			value := m.walk(child, childRule, k, depth+1, collectOnly)
			if !collectOnly {
				out[redact(k, m.secret)] = value
			}
		}
		if !collectOnly {
			return out
		}
	}
	return v
}

// In addition to the discovery rules, guard dictionaries in variable response
// shapes such as google.rpc.ErrorInfo and schema-less operation/log payloads.
func inferredField(parent, key string, value any) fieldRule {
	switch fieldName(parent) {
	case "headers", "annotations", "labels", "userlabels", "metadatas":
		return fieldRule{Withhold: true}
	case "metadata", "commoninstancemetadata", "instancemetadata":
		if key == "items" {
			if _, entries := value.([]any); entries {
				return fieldRule{Each: &fieldRule{Fields: map[string]fieldRule{"value": {Withhold: true}}}}
			}
			if _, entries := value.(map[string]any); entries {
				return fieldRule{Each: &fieldRule{Withhold: true}}
			}
		}
		return fieldRule{Withhold: true}
	}
	return fieldRule{}
}
