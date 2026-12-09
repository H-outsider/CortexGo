package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

type Definition struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Handler     func(ctx context.Context, input json.RawMessage) (json.RawMessage, error)
}

type Registry struct {
	mu    sync.RWMutex
	tools map[string]registeredTool
}

// registeredTool keeps the schema compiled at registration so invocations do
// not re-parse it.
type registeredTool struct {
	def    Definition
	schema *schema
}

// Error represents a tool failure with a client-safe message and the original
// cause retained for logs and audit records.
type Error struct {
	Tool string
	Err  error
}

func (e *Error) Error() string {
	return "tool execution failed"
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) PublicError() (string, string, int) {
	return "tool_error", "tool execution failed", 500
}

func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]registeredTool)}
}

func (r *Registry) Register(def Definition) error {
	compiled, err := def.compile()
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[def.Name]; exists {
		return fmt.Errorf("tool %q is already registered", def.Name)
	}
	r.tools[def.Name] = registeredTool{def: def, schema: compiled}
	return nil
}

func (r *Registry) Get(name string) (Definition, bool) {
	entry, ok := r.lookup(name)
	return entry.def, ok
}

func (r *Registry) lookup(name string) (registeredTool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.tools[name]
	return entry, ok
}

func (r *Registry) Definitions() []Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)

	definitions := make([]Definition, 0, len(names))
	for _, name := range names {
		definitions = append(definitions, r.tools[name].def)
	}
	return definitions
}

func (r *Registry) Invoke(ctx context.Context, name string, input json.RawMessage) (json.RawMessage, error) {
	entry, ok := r.lookup(name)
	if !ok {
		return nil, toolError(name, fmt.Errorf("tool %q is not registered", name))
	}
	if err := validateInput(entry.schema, input); err != nil {
		return nil, toolError(name, fmt.Errorf("validate input: %w", err))
	}
	if ctx == nil {
		ctx = context.Background()
	}

	output, err := safeInvoke(ctx, entry.def.Handler, normalizeInput(input))
	if err != nil {
		return nil, toolError(name, err)
	}
	if len(output) == 0 {
		output = json.RawMessage("null")
	}
	if !json.Valid(output) {
		return nil, toolError(name, fmt.Errorf("tool %q returned invalid JSON", name))
	}
	return output, nil
}

func toolError(name string, err error) error {
	if err == nil {
		return nil
	}
	var existing *Error
	if errors.As(err, &existing) {
		return err
	}
	return &Error{Tool: name, Err: err}
}

func safeInvoke(ctx context.Context, handler func(context.Context, json.RawMessage) (json.RawMessage, error), input json.RawMessage) (output json.RawMessage, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			output = nil
			err = fmt.Errorf("handler panicked: %v", recovered)
		}
	}()
	return handler(ctx, input)
}

// Validate checks the definition, including its full input schema tree.
func (d Definition) Validate() error {
	_, err := d.compile()
	return err
}

func (d Definition) compile() (*schema, error) {
	if !namePattern.MatchString(d.Name) {
		return nil, fmt.Errorf("tool name must match %s", namePattern.String())
	}
	if strings.TrimSpace(d.Description) == "" {
		return nil, fmt.Errorf("tool %q must have a description", d.Name)
	}
	if d.Handler == nil {
		return nil, fmt.Errorf("tool %q must have a handler", d.Name)
	}
	compiled, err := compileSchema(d.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("tool %q has an invalid schema: %w", d.Name, err)
	}
	if compiled.Type != "object" {
		return nil, fmt.Errorf("tool %q schema root must be type object", d.Name)
	}
	return compiled, nil
}

// ValidateInput checks input against the definition's schema. Registry.Invoke
// uses the schema compiled at registration instead of re-parsing it.
func (d Definition) ValidateInput(input json.RawMessage) error {
	compiled, err := compileSchema(d.InputSchema)
	if err != nil {
		return err
	}
	return validateInput(compiled, input)
}
