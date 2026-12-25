package db

// SameOptionalInt64 reports whether both values are unset or equal.
func SameOptionalInt64(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
