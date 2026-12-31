// SPDX-License-Identifier: MIT

package operations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const InputLimit = 2 << 20

var (
	placeholder   = regexp.MustCompile(`\{(\+?)([A-Za-z0-9_]+)\}`)
	segment       = regexp.MustCompile(`^[A-Za-z0-9_.~@+-]+$`)
	domainProject = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+:[a-z0-9][a-z0-9-]*$`)
	logID         = regexp.MustCompile(`^[A-Za-z0-9_.~@+-]+(?:%2[Ff][A-Za-z0-9_.~@+-]+)*$`)
	patterns      sync.Map // discovery pattern → *regexp.Regexp (typed nil for unsupported syntax)
	requestID     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

type request struct {
	path  string
	query url.Values
	body  map[string]json.RawMessage
	paths map[string]string
}

// object rejects duplicate top-level fields rather than letting a later field
// override a validated path, cursor, or requestId.
func object(raw string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(strings.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("expected a JSON object")
	}
	out := map[string]json.RawMessage{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid JSON field")
		}
		name := key.(string)
		if _, ok := out[name]; ok {
			return nil, fmt.Errorf("duplicate JSON field")
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, fmt.Errorf("invalid JSON value")
		}
		out[name] = v
	}
	if _, err := d.Token(); err != nil || d.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("invalid JSON object")
	}
	return out, nil
}

func bind(op operation, raw, project string) (*request, error) {
	params, err := object(raw)
	if err != nil {
		return nil, err
	}
	r := &request{query: url.Values{}, paths: map[string]string{}}
	if op.Body != "" {
		r.body, err = object(string(params["body"]))
		if err != nil {
			return nil, fmt.Errorf("body must be a JSON object")
		}
		delete(params, "body")
	}
	for name := range params {
		if _, ok := op.Parameters[name]; !ok {
			return nil, fmt.Errorf("unknown parameter")
		}
	}
	for name, spec := range op.Parameters {
		value := params[name]
		if name == "project" && len(value) == 0 && spec.Location == "path" && project != "" {
			value, _ = json.Marshal(project)
		}
		if len(value) == 0 {
			if spec.Required || spec.Location == "path" {
				return nil, fmt.Errorf("missing required parameter: %s", name)
			}
			continue
		}
		parts := []json.RawMessage{value}
		if spec.Repeated && bytes.HasPrefix(bytes.TrimSpace(value), []byte("[")) {
			if json.Unmarshal(value, &parts) != nil || len(parts) == 0 {
				return nil, fmt.Errorf("invalid repeated parameter: %s", name)
			}
		}
		for _, part := range parts {
			text, ok := scalar(part, spec)
			if !ok {
				return nil, fmt.Errorf("invalid parameter: %s", name)
			}
			switch spec.Location {
			case "path":
				r.paths[name] = text
			case "query":
				r.query.Add(name, text)
			default:
				return nil, fmt.Errorf("unsupported parameter location: %s", name)
			}
		}
	}
	valid := true
	r.path = "/" + placeholder.ReplaceAllStringFunc(op.Path, func(mark string) string {
		match := placeholder.FindStringSubmatch(mark)
		value := r.paths[match[2]]
		parts := []string{value}
		if match[1] == "+" {
			parts = strings.Split(value, "/")
		}
		if match[1] == "+" && op.Parameters[match[2]].Pattern == "" {
			valid = false // no untyped reserved path expansions
		}
		for i, p := range parts {
			// Logging explicitly expects escaped slashes in the final log ID. Preserve the
			// escape on the wire; reject path traversal, double escaping and other escapes.
			if match[2] == "logName" && i == len(parts)-1 && i > 0 && parts[i-1] == "logs" && logID.MatchString(p) {
				decoded, _ := url.PathUnescape(p)
				for _, component := range strings.Split(decoded, "/") {
					if component == "." || component == ".." {
						valid = false
					}
				}
				continue
			}
			project := match[2] == "project" || (i == 1 && parts[0] == "projects")
			scoped := project && domainProject.MatchString(p)
			if p == "." || p == ".." || (!segment.MatchString(p) && !scoped) {
				valid = false
			}
			parts[i] = url.PathEscape(p)
			if scoped && match[1] == "+" {
				// The colon belongs to the identifier, not a Google REST action suffix.
				parts[i] = strings.ReplaceAll(parts[i], ":", "%3A")
			}
		}
		return strings.Join(parts, "/")
	})
	if !valid || strings.ContainsAny(r.path, "{}?#") {
		return nil, fmt.Errorf("invalid path parameter")
	}
	return r, nil
}

func scalar(raw json.RawMessage, spec parameter) (string, bool) {
	if bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	s := string(raw)
	switch spec.Type {
	case "string":
		if json.Unmarshal(raw, &s) != nil {
			return "", false
		}
	case "integer":
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			return "", false
		}
	case "number":
		if _, err := strconv.ParseFloat(s, 64); err != nil || strings.HasPrefix(s, `"`) {
			return "", false
		}
	case "boolean":
		if s != "true" && s != "false" {
			return "", false
		}
	default:
		return "", false
	}
	return s, (!spec.Required || s != "") && (len(spec.Enum) == 0 || slices.Contains(spec.Enum, s)) && matchesPattern(spec.Pattern, s)
}

func matchesPattern(pattern, value string) bool {
	if pattern == "" {
		return true
	}
	entry, ok := patterns.Load(pattern)
	if !ok {
		compiled, _ := regexp.Compile("^(?:" + pattern + ")$")
		entry, _ = patterns.LoadOrStore(pattern, compiled)
	}
	re := entry.(*regexp.Regexp)
	return re != nil && re.MatchString(value)
}

func (r *request) diagnosticNames() []string {
	var names []string
	for _, key := range []string{"project", "zone", "service"} {
		if value := r.paths[key]; diagnosticID.MatchString(value) {
			names = append(names, value)
		}
	}
	for _, path := range r.paths {
		parts := strings.Split(path, "/")
		if len(parts) >= 2 && parts[0] == "projects" && diagnosticID.MatchString(parts[1]) {
			names = append(names, parts[1])
		}
	}
	return names
}

func (r *request) cursor(source string) (string, bool) {
	if source == "query" {
		return r.query.Get("pageToken"), true
	}
	if raw, ok := r.body["pageToken"]; ok {
		var s string
		ok := json.Unmarshal(raw, &s) == nil && !bytes.Equal(raw, []byte("null"))
		return s, ok
	}
	return "", true
}

func (r *request) next(source, token string) {
	if source == "query" {
		r.query.Set("pageToken", token)
	} else {
		r.body["pageToken"], _ = json.Marshal(token)
	}
}
