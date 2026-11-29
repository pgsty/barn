package failure

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
)

func TestClassifyOutermostClassAndFirstNext(t *testing.T) {
	inner := New(Integrity, errors.New("digest mismatch")).Because("digest").Then("barn image pull u24")
	outer := New(Conflict, fmt.Errorf("start node a: %w", inner)).Because("node_state")
	class, reason, next := Classify(fmt.Errorf("up: %w", outer))
	if class != Conflict || reason != "node_state" || next != "barn image pull u24" {
		t.Fatalf("Classify = %q %q %q", class, reason, next)
	}
}

func TestClassifyWalksJoinedErrors(t *testing.T) {
	joined := errors.Join(errors.New("plain"), WithNext(New(Capability, errors.New("qemu missing")), "barn setup"))
	class, _, next := Classify(joined)
	if class != Capability || next != "barn setup" {
		t.Fatalf("Classify = %q %q", class, next)
	}
}

type typedClassifiedErr struct {
	class  Class
	reason string
}

func (e typedClassifiedErr) Error() string         { return "typed error" }
func (e typedClassifiedErr) FailureClass() Class   { return e.class }
func (e typedClassifiedErr) FailureReason() string { return e.reason }

func TestClassifyTypedErrorsAndOuterOverrides(t *testing.T) {
	inner := typedClassifiedErr{class: Capability, reason: "network_preflight"}
	class, reason, next := Classify(WithNext(fmt.Errorf("wrapped: %w", inner), "barn setup"))
	if class != Capability || reason != "network_preflight" || next != "barn setup" {
		t.Fatalf("Classify typed = %q %q %q", class, reason, next)
	}
	outer := New(Conflict, inner).Because("override")
	class, reason, _ = Classify(outer)
	if class != Conflict || reason != "override" {
		t.Fatalf("outer override = %q %q", class, reason)
	}
}

func TestFallbackPreservesInnerClassAndCancellation(t *testing.T) {
	inner := New(Conflict, errors.New("busy")).Because("deployment_busy").Then("retry")
	wrapped := Fallback(Integrity, fmt.Errorf("outer: %w", inner))
	if class, reason, next := Classify(wrapped); class != Conflict || reason != "deployment_busy" || next != "retry" {
		t.Fatalf("Fallback clobbered inner error: %q %q %q", class, reason, next)
	}
	if class, _, _ := Classify(Fallback(Conflict, fmt.Errorf("canceled: %w", context.Canceled))); class != "" {
		t.Fatalf("Fallback classified context.Canceled as %q", class)
	}
	if class, _, _ := Classify(Fallback(Integrity, fmt.Errorf("disk full: %w", syscall.ENOSPC))); class != "" {
		t.Fatalf("Fallback classified ENOSPC as %q", class)
	}
	if class, _, _ := Classify(Fallback(Integrity, errors.New("plain"))); class != Integrity {
		t.Fatalf("Fallback did not classify plain error: %q", class)
	}
	if Fallback(Integrity, nil) != nil {
		t.Fatal("Fallback(nil) must be nil")
	}
}

func TestUnclassifiedAndMessage(t *testing.T) {
	if class, _, _ := Classify(errors.New("x")); class != "" {
		t.Fatalf("unclassified error got %q", class)
	}
	err := New(Usage, errors.New("bad flag")).Then("barn --help")
	if err.Error() != "bad flag" {
		t.Fatalf("message changed: %q", err.Error())
	}
	if WithNext(nil, "x") != nil {
		t.Fatal("WithNext(nil) must be nil")
	}
}
