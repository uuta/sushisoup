package reviewprotocol

import (
	"fmt"
	"testing"
)

func TestErrorRenderingAndClassification(t *testing.T) {
	err := &Error{
		Class: string(ClassReviewExecutionError), Code: string(CodeInvalidFinalResult),
		Message: "invalid manager result", MustFixDetails: "example.go:12", Uncertain: true,
	}
	wrapped := fmt.Errorf("model call: %w", err)
	if !IsClass(wrapped, ClassValueError, ClassReviewExecutionError) || IsClass(wrapped, ClassValueError) || !IsUncertain(wrapped) {
		t.Fatal("wrapped review error classifications were lost")
	}

	if got := err.Error(); got != "invalid manager result" {
		t.Fatalf("message takes precedence, got %q", got)
	}
	err.Message = ""
	if got := err.Error(); got != "invalid_final_result" {
		t.Fatalf("code takes precedence over class, got %q", got)
	}
	err.Class = ""
	if got := err.Error(); got != "invalid_final_result" || !IsUncertain(wrapped) || IsClass(wrapped, ClassReviewExecutionError) {
		t.Fatalf("unexpected code-only error %q", got)
	}
	if got := NewError(ClassValueError, "").Error(); got != "ValueError" {
		t.Fatalf("class is the final fallback, got %q", got)
	}
}
