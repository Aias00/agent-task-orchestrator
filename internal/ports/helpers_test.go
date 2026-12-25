package ports

import (
	"fmt"
	"testing"
)

func TestEqualOptionalValues(t *testing.T) {
	zero := 0
	one := 1

	for _, tc := range []struct {
		name string
		a, b *int
		want bool
	}{
		{name: "both absent", want: true},
		{name: "one absent", b: &zero, want: false},
		{name: "same value", a: &zero, b: &zero, want: true},
		{name: "different value", a: &zero, b: &one, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Equal(tc.a, tc.b); got != tc.want {
				t.Fatalf("Equal() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsMatchesWrappedAPIError(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &APIError{Code: ErrNotFound, Message: "missing"})
	if !Is(err, ErrNotFound) {
		t.Fatal("Is() did not match wrapped APIError")
	}
	if Is(err, ErrForbidden) {
		t.Fatal("Is() matched the wrong error code")
	}
}
