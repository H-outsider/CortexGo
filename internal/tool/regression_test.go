package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func okHandler(context.Context, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

// An invalid "items" schema used to pass Register and then fail every
// invocation with a schema error.
func TestRegisterRejectsInvalidNestedItemsSchema(t *testing.T) {
	for name, schema := range map[string]string{
		"unsupported keyword": `{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string","pattern":"x"}}}}`,
		"invalid json":        `{"type":"object","properties":{"tags":{"type":"array","items":"nope"}}}`,
	} {
		err := NewRegistry().Register(Definition{Name: "t", Description: "d", InputSchema: json.RawMessage(schema), Handler: okHandler})
		if err == nil {
			t.Fatalf("%s: expected registration error", name)
		}
	}
}

func TestIntegerAcceptsLargeWholeNumbers(t *testing.T) {
	def := Definition{Name: "t", Description: "d", Handler: okHandler,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`)}
	if err := def.ValidateInput(json.RawMessage(`{"n":1e20}`)); err != nil {
		t.Fatalf("1e20 is an integer: %v", err)
	}
	if err := def.ValidateInput(json.RawMessage(`{"n":1.5}`)); err == nil {
		t.Fatal("1.5 must not validate as integer")
	}
}

func TestValidateInputCoversNestedTypes(t *testing.T) {
	def := Definition{Name: "t", Description: "d", Handler: okHandler, InputSchema: json.RawMessage(`{
		"type":"object",
		"properties":{
			"tags":{"type":"array","items":{"type":"string","enum":["a","b"]}},
			"meta":{"type":"object","properties":{"ok":{"type":"boolean"},"none":{"type":"null"},"n":{"type":"number"}},"required":["ok"]},
			"any":{}
		},
		"additionalProperties":false
	}`)}
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	valid := []string{
		`{}`, ``, `{"tags":["a","b"]}`, `{"meta":{"ok":true,"none":null,"n":1.5}}`, `{"any":[1,"x"]}`,
	}
	for _, input := range valid {
		if err := def.ValidateInput(json.RawMessage(input)); err != nil {
			t.Fatalf("%q: %v", input, err)
		}
	}
	invalid := map[string]string{
		`{"tags":["c"]}`:                "input.tags[0] must be one of",
		`{"tags":"a"}`:                  "input.tags must be array",
		`{"meta":{}}`:                   "input.meta.ok is required",
		`{"meta":{"ok":1}}`:             "input.meta.ok must be boolean",
		`{"meta":{"ok":true,"none":1}}`: "input.meta.none must be null",
		`{"meta":{"ok":true,"n":"1"}}`:  "input.meta.n must be number",
		`{"extra":1}`:                   "input.extra is not allowed",
		`[]`:                            "input must be object",
		`{`:                             "invalid JSON",
	}
	for input, want := range invalid {
		err := def.ValidateInput(json.RawMessage(input))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: err = %v, want %q", input, err, want)
		}
	}
}

func TestInvokeHandlesPanicsAndInvalidOutput(t *testing.T) {
	registry := NewRegistry()
	schema := json.RawMessage(`{"type":"object"}`)
	for _, def := range []Definition{
		{Name: "panics", Description: "d", InputSchema: schema, Handler: func(context.Context, json.RawMessage) (json.RawMessage, error) { panic("boom") }},
		{Name: "invalid", Description: "d", InputSchema: schema, Handler: func(context.Context, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{`), nil }},
		{Name: "empty", Description: "d", InputSchema: schema, Handler: func(context.Context, json.RawMessage) (json.RawMessage, error) { return nil, nil }},
	} {
		if err := registry.Register(def); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"panics", "invalid", "missing"} {
		_, err := registry.Invoke(context.Background(), name, nil)
		var toolErr *Error
		if !errors.As(err, &toolErr) || toolErr.Tool != name {
			t.Fatalf("%s: err = %#v", name, err)
		}
	}
	output, err := registry.Invoke(context.Background(), "empty", nil)
	if err != nil || string(output) != "null" {
		t.Fatalf("empty output = %s, %v", output, err)
	}
}
