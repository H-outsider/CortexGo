package apperror

import (
	"errors"
	"fmt"
	"testing"
)

type blankPublicError struct{}

func (blankPublicError) Error() string                      { return "blank" }
func (blankPublicError) PublicError() (string, string, int) { return "", "", 0 }

func TestNewNormalizesStatus(t *testing.T) {
	for status, want := range map[int]int{0: 500, 200: 500, 399: 500, 400: 400, 599: 599, 600: 500} {
		if got := New("c", "m", status).Status; got != want {
			t.Errorf("status %d normalized to %d, want %d", status, got, want)
		}
	}
}

func TestNilHandling(t *testing.T) {
	if Wrap(nil, "c", "m", 400) != nil || From(nil) != nil || Detail(nil) != "" {
		t.Fatal("nil inputs must produce nil/empty results")
	}
	var e *Error
	if e.Error() != "" || e.Unwrap() != nil {
		t.Fatal("nil *Error methods must be safe")
	}
}

func TestFromFindsWrappedApplicationError(t *testing.T) {
	inner := New("not_found", "missing", 404)
	wrapped := fmt.Errorf("loading: %w", inner)
	if got := From(wrapped); got != inner {
		t.Fatalf("From = %#v, want the wrapped *Error", got)
	}
	var target *Error
	if !errors.As(wrapped, &target) || target.Status != 404 {
		t.Fatalf("errors.As failed: %#v", target)
	}
}

func TestFromDefaultsBlankPublicFields(t *testing.T) {
	got := From(fmt.Errorf("ctx: %w", blankPublicError{}))
	if got.Code != "application_error" || got.Message != "request failed" || got.Status != 500 {
		t.Fatalf("got %#v", got)
	}
	if !errors.Is(got, got.Unwrap()) || !errors.As(got, new(blankPublicError)) {
		t.Fatal("cause chain must remain inspectable")
	}
}

func TestDetailSkipsRedundantCauses(t *testing.T) {
	root := errors.New("root")
	chain := fmt.Errorf("outer: %w", root)
	if got := Detail(chain); got != "outer: root" {
		t.Fatalf("Detail = %q", got)
	}
	if got := Detail(Wrap(chain, "c", "m", 500)); got != "c: m: outer: root" {
		t.Fatalf("Detail = %q", got)
	}
}
