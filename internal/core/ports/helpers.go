package ports

import "errors"

// Equal compares optional values without making callers handle nil pointers.
// It is a core-domain helper and does not depend on persistence codecs.
func Equal[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Is reports whether err contains an APIError with the requested code.
// Error matching belongs to the shared contract rather than a storage codec.
func Is(err error, code ErrorCode) bool {
	var api *APIError
	return errors.As(err, &api) && api.Code == code
}
