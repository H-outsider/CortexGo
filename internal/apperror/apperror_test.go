package apperror

import (
	"errors"
	"strings"
	"testing"
)

type classifiedError struct{}

func (classifiedError) Error() string { return "classified detail" }

func (classifiedError) PublicError() (string, string, int) {
	return "classified", "safe message", 409
}

func TestFromSanitizesUnknownAndClassifiedErrors(t *testing.T) {
	unknown := errors.New("postgres://user:secret@db/app and /private/path")
	public := From(unknown)
	if public.Code != "internal_error" || public.Message != "internal server error" || public.Status != 500 {
		t.Fatalf("unknown public error = %#v", public)
	}
	if strings.Contains(public.Error(), "postgres://") || strings.Contains(public.Error(), "/private/path") {
		t.Fatalf("unknown error leaked detail: %v", public)
	}
	if !strings.Contains(Detail(unknown), "postgres://user:secret@db/app") {
		t.Fatalf("detail lost internal cause: %q", Detail(unknown))
	}

	classified := From(classifiedError{})
	if classified.Code != "classified" || classified.Message != "safe message" || classified.Status != 409 {
		t.Fatalf("classified public error = %#v", classified)
	}
	if Detail(classified) != "classified: safe message: classified detail" {
		t.Fatalf("classified detail = %q", Detail(classified))
	}
}

func TestWrapPreservesCauseAndPublicMessage(t *testing.T) {
	cause := errors.New("Authorization: Bearer secret")
	err := Wrap(cause, "provider_error", "provider request failed", 502)
	if err.Error() != "provider_error: provider request failed" || !errors.Is(err, cause) {
		t.Fatalf("wrapped error = %v", err)
	}
	if !strings.Contains(Detail(err), "Authorization: Bearer secret") {
		t.Fatalf("detail = %q", Detail(err))
	}
}
