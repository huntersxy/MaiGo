//go:build amd64

package expressionvector

import "github.com/klauspost/cpuid/v2"

func init() {
	if cpuid.CPU.Supports(cpuid.AVX2, cpuid.F16C, cpuid.FMA3) {
		expressionTQ4ScoreDot = func(packed []byte, evens, odds []float32) float32 {
			return dotExpressionTQ4QueryAVX2(&packed[0], &evens[0], &odds[0], &expressionTQ4LevelBytes[0], len(packed))
		}
		expressionTQ4PackedDot = func(a, b []byte) float32 {
			return dotExpressionTQ4RowsAVX2(&a[0], &b[0], &expressionTQ4LevelBytes[0], len(a))
		}
	}
}

// The encoder only produces rows in multiples of 32 bytes. Query
// halves each have exactly n floats, and table has 32 bytes.
//
//go:noescape
func dotExpressionTQ4QueryAVX2(packed *byte, evens, odds *float32, table *byte, n int) float32

//go:noescape
func dotExpressionTQ4RowsAVX2(a, b, table *byte, n int) float32
