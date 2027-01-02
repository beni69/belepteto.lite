package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

// apiSpec is the parsed OpenAPI specification. Tests check the routes against
// it, and every response that apiCall receives.
type apiSpec struct {
	root       map[string]any
	operations map[string]map[string]any // by "GET /users/{id}"
}

func loadAPISpec(t *testing.T) *apiSpec {
	t.Helper()
	spec := &apiSpec{operations: make(map[string]map[string]any)}
	if err := yaml.Unmarshal(openAPISpec, &spec.root); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	for path, item := range spec.root["paths"].(map[string]any) {
		for method, operation := range item.(map[string]any) {
			if method != "parameters" {
				spec.operations[strings.ToUpper(method)+" "+path] = operation.(map[string]any)
			}
		}
	}
	return spec
}

// resolve follows a $ref to another part of the specification.
func (spec *apiSpec) resolve(node any) (map[string]any, error) {
	object, _ := node.(map[string]any)
	ref, ok := object["$ref"].(string)
	if !ok {
		return object, nil
	}
	var target any = spec.root
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		parent, _ := target.(map[string]any)
		if target, ok = parent[part]; !ok {
			return nil, fmt.Errorf("broken reference %s", ref)
		}
	}
	return spec.resolve(target)
}

// check reports where a JSON value differs from its schema. Undocumented fields
// are differences too. It supports the keywords that the specification uses for
// responses.
func (spec *apiSpec) check(path string, node, value any) []string {
	schema, err := spec.resolve(node)
	if err != nil {
		return []string{err.Error()}
	}
	if parts, ok := schema["allOf"].([]any); ok {
		merged := map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}
		for _, part := range parts {
			resolved, err := spec.resolve(part)
			if err != nil {
				return []string{err.Error()}
			}
			maps.Copy(merged["properties"].(map[string]any), resolved["properties"].(map[string]any))
			merged["required"] = append(merged["required"].([]any), resolved["required"].([]any)...)
		}
		schema = merged
	}
	if want, ok := schema["const"]; ok && want != value {
		return []string{fmt.Sprintf("%s is %v, want %v", path, value, want)}
	}
	if allowed, ok := schema["enum"].([]any); ok && !slices.Contains(allowed, value) {
		return []string{fmt.Sprintf("%s has the undocumented value %v", path, value)}
	}

	types, ok := schema["type"].([]any)
	if !ok && schema["type"] != nil {
		types = []any{schema["type"]}
	}
	actual := ""
	switch v := value.(type) {
	case nil:
		actual = "null"
	case bool:
		actual = "boolean"
	case string:
		actual = "string"
	case float64:
		actual = "integer"
		if v != float64(int64(v)) {
			actual = "number"
		}
	case []any:
		actual = "array"
	case map[string]any:
		actual = "object"
	}
	if types != nil && !slices.Contains(types, any(actual)) {
		return []string{fmt.Sprintf("%s is %s, want %v", path, actual, types)}
	}

	var problems []string
	switch v := value.(type) {
	case []any:
		for i, item := range v {
			problems = append(problems, spec.check(fmt.Sprintf("%s[%d]", path, i), schema["items"], item)...)
		}
	case map[string]any:
		properties, _ := schema["properties"].(map[string]any)
		for name, item := range v {
			if property, ok := properties[name]; ok {
				problems = append(problems, spec.check(path+"."+name, property, item)...)
			} else {
				problems = append(problems, path+"."+name+" is not documented")
			}
		}
		required, _ := schema["required"].([]any)
		for _, name := range required {
			if _, ok := v[name.(string)]; !ok {
				problems = append(problems, fmt.Sprintf("%s.%v is missing", path, name))
			}
		}
	}
	return problems
}

// checkResponse compares a response with the operation that served it.
func (spec *apiSpec) checkResponse(t *testing.T, method, path string, resp *http.Response, body []byte) {
	t.Helper()
	path, _, _ = strings.Cut(path, "?")
	var operation map[string]any
	name := ""
	for candidate, op := range spec.operations {
		candidateMethod, template, _ := strings.Cut(candidate, " ")
		pattern := regexp.MustCompile(`\\\{\w+\\\}`).ReplaceAllString(regexp.QuoteMeta(template), `[^/]+`)
		exact := template == path
		if candidateMethod == method && (exact || operation == nil && regexp.MustCompile("^"+pattern+"$").MatchString(path)) {
			operation, name = op, candidate
		}
	}
	if operation == nil {
		t.Errorf("%s %s is not documented", method, path)
		return
	}
	documented, ok := operation["responses"].(map[string]any)[fmt.Sprint(resp.StatusCode)]
	if !ok {
		t.Errorf("%s: status %d is not documented: %s", name, resp.StatusCode, body)
		return
	}
	response, err := spec.resolve(documented)
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	content, _ := response["content"].(map[string]any)
	if content == nil {
		if len(body) != 0 {
			t.Errorf("%s: undocumented body: %s", name, body)
		}
		return
	}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	media, ok := content[mediaType].(map[string]any)
	if !ok {
		t.Errorf("%s: undocumented content type %q", name, mediaType)
		return
	}
	if mediaType != "application/json" {
		return
	}
	var value any
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&value); err != nil {
		t.Errorf("%s: decode body: %v", name, err)
		return
	}
	for _, problem := range spec.check("body", media["schema"], value) {
		t.Errorf("%s %d: %s", name, resp.StatusCode, problem)
	}
}

func TestOpenAPIMatchesServedRoutes(t *testing.T) {
	spec := loadAPISpec(t)
	for _, advanced := range []bool{false, true} {
		router := chi.NewRouter()
		(&server{advanced: advanced}).mountAPI(router)
		served := make(map[string]bool)
		err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			served[method+" "+route] = true
			return nil
		})
		if err != nil {
			t.Fatalf("walk routes: %v", err)
		}
		for operation := range served {
			if spec.operations[operation] == nil {
				t.Errorf("advanced=%v: %s is served but not in openapi.yaml", advanced, operation)
			}
		}
		for operation := range spec.operations {
			if !served[operation] {
				t.Errorf("advanced=%v: %s is in openapi.yaml but not served", advanced, operation)
			}
		}
	}
}

func TestOpenAPIIsConsistent(t *testing.T) {
	spec := loadAPISpec(t)

	// Every reference leads somewhere.
	var walk func(node any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			if _, err := spec.resolve(v); err != nil {
				t.Error(err)
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(spec.root)

	ids := make(map[string]bool)
	for name, operation := range spec.operations {
		id, _ := operation["operationId"].(string)
		if id == "" || ids[id] {
			t.Errorf("%s: operationId %q is missing or repeated", name, id)
		}
		ids[id] = true
	}

	schema, err := spec.resolve(map[string]any{"$ref": "#/components/schemas/Scope"})
	if err != nil {
		t.Fatal(err)
	}
	var scopes []string
	for _, scope := range schema["enum"].([]any) {
		scopes = append(scopes, scope.(string))
	}
	if !slices.Equal(scopes, apiScopes) {
		t.Errorf("documented scopes = %v, want %v", scopes, apiScopes)
	}
}
