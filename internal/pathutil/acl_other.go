//go:build !darwin

package pathutil

// POSIX ACL grants are reflected in the group mode mask.
func checkACL(int, string, bool) error { return nil }
