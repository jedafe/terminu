//go:build !linux

package files

// Non-Linux hosts have no openat2: the kernel enforcement layer is
// absent and every operation takes the portable evaluate-then-use path
// with its documented priced evaluation/use race. The honest shape is
// absence, never a pretending shim.

func openat2Supported() bool { return false }
