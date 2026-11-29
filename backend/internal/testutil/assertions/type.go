// Package assertions provides test assertions without application dependencies,
// so in-package service tests can use them without an import cycle.
package assertions

import (
	"reflect"
	"testing"
)

// RequireType reports the unexpected dynamic type at the calling assertion.
func RequireType[T any](t testing.TB, value any) T {
	t.Helper()
	typed, ok := value.(T)
	if !ok {
		t.Fatalf("expected %v, got %T", reflect.TypeFor[T](), value)
	}
	return typed
}
