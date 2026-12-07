package lambda

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// Test_snapshotSizes fails when a version or a saved function grows past
// the size the snapshot and restore benchmarks' memory gate was measured
// at. A snapshot copies every version and every function, and a restore
// decodes them, so each byte here is paid once per version or function. A
// version stays in the 448-byte size class; a setting most functions do not
// have goes in functionExtras, which costs a function one pointer.
func Test_snapshotSizes(t *testing.T) {
	require.LessOrEqual(t, unsafe.Sizeof(version{}), uintptr(448), "version")
	require.LessOrEqual(t, unsafe.Sizeof(functionData{}), uintptr(136), "functionData")
}
