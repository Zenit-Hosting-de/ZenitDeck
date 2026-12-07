package playbooks

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func lim() Limits { return DefaultLimits() }

func mustParam(t *testing.T, js string) Parameter {
	t.Helper()
	var p Parameter
	if err := decodeStrict([]byte(js), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.validate(lim()); err != nil {
		t.Fatalf("validate %s: %v", js, err)
	}
	return p
}

func TestParameterValidation(t *testing.T) {
	tests := []struct {
		name    string
		param   string
		value   string
		want    any
		wantErr string
	}{
		{"string ok", `{"name":"s","type":"string","pattern":"[a-z]+"}`, `"abc"`, "abc", ""},
		{"string pattern anchored", `{"name":"s","type":"string","pattern":"[a-z]+"}`, `"abc;rm"`, nil, "does not match"},
		{"string too long", `{"name":"s","type":"string","max_length":3}`, `"abcd"`, nil, "length"},
		{"string control char", `{"name":"s","type":"string"}`, `"a\nb"`, nil, "control"},
		{"string wrong type", `{"name":"s","type":"string"}`, `5`, nil, "expected a string"},
		{"int ok", `{"name":"n","type":"int","min":1,"max":10}`, `5`, int64(5), ""},
		{"int below min", `{"name":"n","type":"int","min":1}`, `0`, nil, ">= 1"},
		{"int above max", `{"name":"n","type":"int","max":10}`, `11`, nil, "<= 10"},
		{"int fraction", `{"name":"n","type":"int"}`, `1.5`, nil, "integer"},
		{"int string", `{"name":"n","type":"int"}`, `"1"`, nil, "integer"},
		{"bool ok", `{"name":"b","type":"bool"}`, `true`, true, ""},
		{"bool wrong", `{"name":"b","type":"bool"}`, `"true"`, nil, "true or false"},
		{"enum ok", `{"name":"e","type":"enum","options":["a","b"]}`, `"b"`, "b", ""},
		{"enum unknown", `{"name":"e","type":"enum","options":["a","b"]}`, `"c"`, nil, "not one of"},
		{"list ok", `{"name":"l","type":"list","pattern":"[a-z]+","max_items":3}`, `["a","b"]`, []string{"a", "b"}, ""},
		{"list too many", `{"name":"l","type":"list","max_items":1}`, `["a","b"]`, nil, "items"},
		{"list too few", `{"name":"l","type":"list","min_items":1}`, `[]`, nil, "items"},
		{"list duplicate", `{"name":"l","type":"list"}`, `["a","a"]`, nil, "duplicate"},
		{"list non string", `{"name":"l","type":"list"}`, `[1]`, nil, "strings"},
		{"list item pattern", `{"name":"l","type":"list","pattern":"[a-z]+"}`, `["a","B"]`, nil, "does not match"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := mustParam(t, tc.param)
			got, err := p.coerce(json.RawMessage(tc.value), lim())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if gj, wj := mustJSON(got), mustJSON(tc.want); string(gj) != string(wj) {
				t.Fatalf("got %s, want %s", gj, wj)
			}
		})
	}
}

func TestParameterDefinitionErrors(t *testing.T) {
	tests := []struct {
		name, param, wantErr string
	}{
		{"bad name", `{"name":"Bad","type":"string"}`, "parameter name"},
		{"unknown type", `{"name":"x","type":"float"}`, "unknown type"},
		{"enum without options", `{"name":"x","type":"enum"}`, "options"},
		{"pattern on int", `{"name":"x","type":"int","pattern":"1"}`, "only for string"},
		{"min on string", `{"name":"x","type":"string","min":1}`, "only for int"},
		{"min > max", `{"name":"x","type":"int","min":5,"max":1}`, "min > max"},
		{"bad regex", `{"name":"x","type":"string","pattern":"("}`, "invalid pattern"},
		{"bad default", `{"name":"x","type":"int","default":"a"}`, "invalid default"},
		{"options on list", `{"name":"x","type":"list","options":["a"]}`, "only for enum"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var p Parameter
			if err := decodeStrict([]byte(tc.param), &p); err != nil {
				t.Fatal(err)
			}
			err := p.validate(lim())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolveParams(t *testing.T) {
	d := Definition{Parameters: []Parameter{
		mustParam(t, `{"name":"port","type":"int","default":22,"min":1,"max":65535}`),
		mustParam(t, `{"name":"user","type":"string","required":true}`),
		mustParam(t, `{"name":"flag","type":"bool"}`),
		mustParam(t, `{"name":"list","type":"list"}`),
	}}
	tests := []struct {
		name, in, want, wantErr string
	}{
		{"defaults", `{"user":"bob"}`, `{"flag":false,"list":[],"port":22,"user":"bob"}`, ""},
		{"override", `{"user":"bob","port":2222,"flag":true,"list":["a"]}`, `{"flag":true,"list":["a"],"port":2222,"user":"bob"}`, ""},
		{"null uses default", `{"user":"bob","port":null}`, `{"flag":false,"list":[],"port":22,"user":"bob"}`, ""},
		{"missing required", `{}`, "", "user is required"},
		{"empty required", `{"user":""}`, "", "user is required"},
		{"unknown", `{"user":"bob","x":1}`, "", "unknown parameter"},
		{"not an object", `[1]`, "", "JSON object"},
		{"invalid value", `{"user":"bob","port":0}`, "", ">= 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := ResolveParams(d, []byte(tc.in), lim())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := string(mustJSON(v)); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestParseDefinition(t *testing.T) {
	valid := `{"name":"demo","title":"Demo","parameters":[{"name":"unit","type":"string","default":"nginx.service"}],
		"steps":[{"id":"s1","name":"Restart","kind":"service","action":{"unit":"${unit}","operation":"restart"}}]}`
	tests := []struct {
		name, js, wantErr string
	}{
		{"valid", valid, ""},
		{"unknown top field", `{"name":"demo","title":"D","x":1,"steps":[]}`, "unknown field"},
		{"bad name", strings.Replace(valid, `"demo"`, `"Demo!"`, 1), "name must match"},
		{"no title", strings.Replace(valid, `"title":"Demo"`, `"title":" "`, 1), "title is required"},
		{"no steps", `{"name":"demo","title":"D","steps":[]}`, "at least one step"},
		{"unknown kind", strings.Replace(valid, `"service"`, `"shell"`, 1), "unknown action kind"},
		{"unknown action field", strings.Replace(valid, `"operation"`, `"command"`, 1), "unknown field"},
		{"unknown param ref", strings.Replace(valid, `${unit}`, `${nope}`, 1), "unknown parameter"},
		{"invalid default renders", strings.Replace(valid, `nginx.service`, `nginx;rm`, 1), "unit"},
		{"bad operation", strings.Replace(valid, `"restart"`, `"kill"`, 1), "operation must be"},
		{"duplicate step", `{"name":"demo","title":"D","steps":[
			{"id":"a","name":"x","kind":"service","action":{"unit":"a.service","operation":"start"}},
			{"id":"a","name":"y","kind":"service","action":{"unit":"a.service","operation":"stop"}}]}`, "duplicate step id"},
		{"unknown fact", `{"name":"demo","title":"D","steps":[{"id":"a","name":"x","kind":"service","when":{"facts":{"kernel":["x"]}},
			"action":{"unit":"a.service","operation":"start"}}]}`, "unknown fact"},
		{"when param must be bool", `{"name":"demo","title":"D","parameters":[{"name":"p","type":"string"}],"steps":[{"id":"a","name":"x",
			"kind":"service","when":{"param":"p"},"action":{"unit":"a.service","operation":"start"}}]}`, "bool parameter"},
		{"trailing data", valid + `{}`, "trailing"},
		{"too large", `{"name":"` + strings.Repeat("a", 300<<10) + `"}`, "larger than"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.js), lim())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestParamWithoutDefaultChecksFieldsOnly(t *testing.T) {
	js := `{"name":"demo","title":"D","parameters":[{"name":"unit","type":"string","required":true}],
		"steps":[{"id":"a","name":"x","kind":"service","action":{"unit":"${unit}","operation":"restart"}}]}`
	if _, err := Parse([]byte(js), lim()); err != nil {
		t.Fatal(err)
	}
}

func TestBuiltinsValid(t *testing.T) {
	b, err := Builtins(lim())
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range b {
		names[p.Definition.Name] = true
		if p.ID != BuiltinID(p.Definition.Name) || !p.Builtin {
			t.Fatalf("builtin %s: bad id/flag", p.Definition.Name)
		}
	}
	for _, n := range []string{"server-haerten", "admin-benutzer", "sicherheitsupdates"} {
		if !names[n] {
			t.Fatalf("builtin %s missing", n)
		}
	}
	// The schema is valid JSON and lists every kind.
	var schema map[string]any
	if err := json.Unmarshal(SchemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	for _, k := range Kinds() {
		if !strings.Contains(string(SchemaJSON), `"`+string(k)+`"`) {
			t.Fatalf("schema misses kind %s", k)
		}
	}
}
