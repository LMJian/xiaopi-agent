package contracts

import (
	"encoding/json"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"os"
	"regexp"
	"testing"
)

func TestSharedContracts(t *testing.T) {
	var doc map[string]any
	raw, e := os.ReadFile("../../../contracts/mvp-v1.schema.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &doc); e != nil {
		t.Fatal(e)
	}
	c := jsonschema.NewCompiler()
	url := "https://personal-agent.invalid/contracts/mvp-v1"
	if e = c.AddResource(url, doc); e != nil {
		t.Fatal(e)
	}
	defs := doc["$defs"].(map[string]any)
	if defs["Login"] != nil || defs["PasswordLogin"] != nil {
		t.Fatal("email/password login must be removed from the current contract")
	}
	for name := range defs {
		if _, e = c.Compile(url + "#/$defs/" + name); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
	}
	var samples map[string]any
	raw, e = os.ReadFile("../../../contracts/examples.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &samples); e != nil {
		t.Fatal(e)
	}
	for name, v := range samples {
		sch, e := c.Compile(url + "#/$defs/" + name)
		if e != nil {
			t.Fatal(e)
		}
		if e = sch.Validate(v); e != nil {
			t.Fatalf("example %s invalid: %v", name, e)
		}
	}
	negative := map[string]any{"RunState": "delivered", "OperationState": "approved", "Resolution": map[string]any{"expected_version": float64(1), "decision": "force_retry", "note": "x", "idempotency_key": "00000000-0000-4000-8000-000000000001"}, "Condition": map[string]any{"id": "steps", "kind": "health.daily_steps"}}
	for name, v := range negative {
		sch, e := c.Compile(url + "#/$defs/" + name)
		if e != nil {
			t.Fatal(e)
		}
		if e = sch.Validate(v); e == nil {
			t.Fatalf("invalid %s accepted", name)
		}
	}
	var api map[string]any
	raw, e = os.ReadFile("../../../contracts/openapi.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &api); e != nil {
		t.Fatal(e)
	}
	paths := api["paths"].(map[string]any)
	for path, method := range map[string]string{
		"/v1/activities":                                                 "get",
		"/v1/conversation-digests":                                       "post",
		"/v1/proactive-topics/task-review/preview":                       "get",
		"/v1/conversations/{id}/messages/{message_id}/memory-references": "get",
	} {
		operations, _ := paths[path].(map[string]any)
		if operations[method] == nil {
			t.Errorf("missing %s %s", method, path)
		}
	}
	if paths["/v1/auth/sessions"] != nil {
		t.Fatal("the removed email/password endpoint must not be documented")
	}
	templateParam := regexp.MustCompile(`\{[^}]+\}`)
	templates := make(map[string]string, len(paths))
	for path := range paths {
		template := templateParam.ReplaceAllString(path, "{}")
		if previous, exists := templates[template]; exists {
			t.Fatalf("duplicate OpenAPI path template: %s and %s", previous, path)
		}
		templates[template] = path
	}
	deviceDelete := paths["/v1/devices/{id}"].(map[string]any)["delete"].(map[string]any)
	responses := deviceDelete["responses"].(map[string]any)
	revoked, ok := responses["204"].(map[string]any)
	if !ok || revoked["content"] != nil || responses["202"] != nil || deviceDelete["x-implementation"] != "implemented" {
		t.Fatal("revoking a single device must document 204 without a response body")
	}
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, v := range x {
				if k == "$ref" {
					ref := v.(string)
					const prefix = "./mvp-v1.schema.json#/$defs/"
					if len(ref) < len(prefix) || ref[:len(prefix)] != prefix {
						t.Fatalf("unexpected ref %s", ref)
					}
					if _, ok := defs[ref[len(prefix):]]; !ok {
						t.Fatalf("unresolved ref %s", ref)
					}
				} else {
					visit(v)
				}
			}
		case []any:
			for _, v := range x {
				visit(v)
			}
		}
	}
	visit(api)
}
