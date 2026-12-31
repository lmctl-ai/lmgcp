// SPDX-License-Identifier: MIT

package operations

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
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
		"credential", "credentials", "secretaccesskey", "presharedkey", "rawkey", "rsaencryptedkey",
		"pairingkey":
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
		if echoPrefix(item) != "" {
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
	return s.matcher().replace(message)
}

// Index only the first eight characters, so even a very long secret can be
// matched against a truncated echo without allocating all of its prefixes.
const minEchoLength = 8

type echoMatcher map[string][]string

func echoPrefix(s string) string {
	end := 0
	for range minEchoLength {
		if end == len(s) {
			return ""
		}
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	return s[:end]
}

func (s sensitiveValues) matcher() echoMatcher {
	out := make(echoMatcher, len(s))
	add := func(value string) {
		prefix := echoPrefix(value)
		out[prefix] = append(out[prefix], value[len(prefix):])
	}
	for value := range s {
		// Google can quote a value verbatim or repeat the JSON-encoded request.
		add(value)
		var plain bytes.Buffer
		enc := json.NewEncoder(&plain)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(value)
		quoted, _ := json.Marshal(value)
		for _, escaped := range []string{strings.TrimSuffix(plain.String(), "\n"), string(quoted)} {
			if v := escaped[1 : len(escaped)-1]; v != value {
				add(v)
			}
		}
	}
	return out
}

func (m echoMatcher) replace(message string) string { return m.replaceExcept(message, nil) }

func (m echoMatcher) replaceExcept(message string, public []string) string {
	if len(m) == 0 {
		return message
	}
	var result strings.Builder
	for offset := 0; offset < len(message); {
		keep := 0
		for _, value := range public {
			if strings.HasPrefix(message[offset:], value) && publicBoundary(message[offset+len(value):]) {
				keep = max(keep, len(value))
			}
		}
		if keep > 0 {
			result.WriteString(message[offset : offset+keep])
			offset += keep
			continue
		}
		p := echoPrefix(message[offset:])
		if p == "" {
			result.WriteString(message[offset:])
			break
		}
		longest := 0
		after := offset + len(p)
		for _, rest := range m[p] {
			n := 0
			for n < len(rest) && after+n < len(message) && rest[n] == message[after+n] {
				n++
			}
			// Full echoes can be embedded anywhere. A partial echo must end
			// at a truncation marker or at a token boundary, not mid-word.
			end := after + n
			if n == len(rest) || end == len(message) || strings.ContainsRune(" ….'\"`\t\r\n,:;)]}", rune(message[end])) || strings.HasPrefix(message[end:], "…") {
				longest = max(longest, len(p)+n)
			}
		}
		if longest != 0 {
			result.WriteString("[WITHHELD]")
			offset += longest
		} else {
			_, size := utf8.DecodeRuneInString(message[offset:])
			result.WriteString(message[offset : offset+size])
			offset += size
		}
	}
	return result.String()
}

func publicBoundary(rest string) bool {
	return rest == "" || strings.ContainsRune(" \t\r\n'\"`),;]}", rune(rest[0])) ||
		(rest[0] == '.' && (len(rest) == 1 || strings.ContainsRune(" \t\r\n", rune(rest[1]))))
}

type masker struct {
	graph    map[string]fieldRule
	known    sensitiveValues
	secret   string
	response bool
	messages echoMatcher
	public   []string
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
				item = m.messages.replaceExcept(item, m.public)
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
	case "headers", "annotations", "metadatas":
		return fieldRule{Withhold: true}
	case "md5authenticationkeys":
		return fieldRule{Withhold: key == "key"}
	case "metadata", "commoninstancemetadata", "instancemetadata":
		if key == "fingerprint" || key == "kind" {
			return fieldRule{}
		}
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
