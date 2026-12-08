//go:build !unix

package exec

import (
	"context"
	"io"
)

// WrapOutputBackpressure reports w unchanged: only Unix processes inherit a
// non-blocking stdout/stderr where a full pipe yields EAGAIN (Rust #66219).
func WrapOutputBackpressure(_ context.Context, w io.Writer) io.Writer { return w }
