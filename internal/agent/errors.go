package agent

import (
	"errors"
	"fmt"
)

// ErrInvalidAgent indicates that the Agent or one of its required inputs is
// not configured correctly.
var ErrInvalidAgent = errors.New("agent: invalid configuration")

// ConfigError identifies the invalid dependency or input field.
type ConfigError struct {
	Field string
	Value string
}

func (e *ConfigError) Error() string {
	if e.Value == "" {
		return fmt.Sprintf("agent: %s is required", e.Field)
	}
	return fmt.Sprintf("agent: %s is invalid: %s", e.Field, e.Value)
}

func (e *ConfigError) Unwrap() error { return ErrInvalidAgent }

func (e *ConfigError) PublicError() (string, string, int) {
	if e != nil && e.Field == "sessionID" {
		return "invalid_request", "invalid request", 400
	}
	return "configuration_error", "service is not configured correctly", 500
}
