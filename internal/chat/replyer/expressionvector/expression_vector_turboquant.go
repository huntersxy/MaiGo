package expressionvector

import (
	"math"
	"math/bits"
	"math/rand/v2"
	"sync"
)

// expressionTQ4Levels is the 16-level Lloyd–Max codebook for a standard
// normal. After randomized orthogonal mixing, unit-vector coordinates
// scaled by sqrt(d) are approximately standard normal.
// The centroids are rounded to binary16 so SIMD and scalar decoding
// use the same codebook. Store low and high bytes as separate tables.
var expressionTQ4LevelBytes = [32]byte{
	119, 35, 121, 6, 138, 65, 53, 28, 28, 53, 65, 138, 6, 121, 35, 119,
	193, 192, 190, 189, 187, 185, 182, 176, 48, 54, 57, 59, 61, 62, 64, 65,
}

var expressionTQ4Levels = func() (out [16]float32) {
	for i := range out {
		h := uint32(expressionTQ4LevelBytes[i]) | uint32(expressionTQ4LevelBytes[i+16])<<8
		sign := (h & 0x8000) << 16
		exp := ((h>>10)&31 + 112) << 23 // all centroids are normal binary16
		out[i] = math.Float32frombits(sign | exp | (h&1023)<<13)
	}
	return
}()

var expressionTQ4Products = func() (out [256]float32) {
	for a, x := range expressionTQ4Levels {
		for b, y := range expressionTQ4Levels {
			out[a<<4|b] = x * y
		}
	}
	return
}()

type expressionTQ4Code struct {
	packed  []byte
	invNorm float32 // inverse norm in codebook units
}

type expressionTQ4Rotation struct {
	inputSigns  []float32
	outputSigns []float32
	permutation []int
}

var expressionTQ4Rotations sync.Map // map[int]*expressionTQ4Rotation

func supportsExpressionTQ4(d int) bool {
	return d >= 64 && d <= 8192 && d%64 == 0
}

// Use a signed permutation and block Walsh–Hadamard transforms, not a
// dense Haar matrix. Each block is orthogonal and costs O(d log d) in
// total, also for dimensions such as 768 and 1536.
func expressionTQ4RotationFor(d int) *expressionTQ4Rotation {
	if cached, ok := expressionTQ4Rotations.Load(d); ok {
		return cached.(*expressionTQ4Rotation)
	}
	rng := rand.New(rand.NewPCG(0x542d514d5345, uint64(d)))
	p := &expressionTQ4Rotation{
		inputSigns:  make([]float32, d),
		outputSigns: make([]float32, d),
		permutation: rng.Perm(d),
	}
	for i := range p.inputSigns {
		p.inputSigns[i] = 1 - 2*float32(rng.Uint64()&1)
		p.outputSigns[i] = 1 - 2*float32(rng.Uint64()&1)
	}
	actual, _ := expressionTQ4Rotations.LoadOrStore(d, p)
	return actual.(*expressionTQ4Rotation)
}

func (p *expressionTQ4Rotation) rotate(dst, src []float32, scale float32) {
	for i, j := range p.permutation {
		dst[i] = src[j] * p.inputSigns[i]
	}
	for base := 0; base < len(dst); {
		block := 1 << (bits.Len(uint(len(dst)-base)) - 1)
		x := dst[base : base+block]
		for step := 1; step < block; step *= 2 {
			for i := 0; i < block; i += 2 * step {
				left, right := x[i:i+step], x[i+step:i+2*step]
				for j, a := range left {
					b := right[j]
					left[j], right[j] = a+b, a-b
				}
			}
		}
		factor := scale / float32(math.Sqrt(float64(block)))
		for i, x0 := range x {
			x[i] = x0 * factor * p.outputSigns[base+i]
		}
		base += block
	}
}

func expressionTQ4Nearest(x float32) byte {
	low, high := 0, len(expressionTQ4Levels)-1
	for low < high {
		mid := (low + high) / 2
		if x < (expressionTQ4Levels[mid]+expressionTQ4Levels[mid+1])*0.5 {
			high = mid
		} else {
			low = mid + 1
		}
	}
	return byte(low)
}

func encodeExpressionTQ4(v []float32, invNorm float32, scratch []float32) *expressionTQ4Code {
	d := len(v)
	if !supportsExpressionTQ4(d) || invNorm <= 0 || math.IsNaN(float64(invNorm)) || math.IsInf(float64(invNorm), 0) {
		return nil
	}
	if cap(scratch) < d {
		scratch = make([]float32, d)
	}
	rotated := scratch[:d]
	expressionTQ4RotationFor(d).rotate(rotated, v, invNorm*float32(math.Sqrt(float64(d))))
	code := &expressionTQ4Code{packed: make([]byte, d/2)}
	var norm2 float64
	for i := range code.packed {
		x, y := rotated[2*i], rotated[2*i+1]
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) || math.IsNaN(float64(y)) || math.IsInf(float64(y), 0) {
			return nil
		}
		a, b := expressionTQ4Nearest(x), expressionTQ4Nearest(y)
		code.packed[i] = a | b<<4
		x, y = expressionTQ4Levels[a], expressionTQ4Levels[b]
		norm2 += float64(x*x + y*y)
	}
	code.invNorm = float32(1 / math.Sqrt(norm2))
	return code
}

type expressionTQ4QueryParts struct{ even, odd []float32 }

func expressionTQ4Query(unit []float32) expressionTQ4QueryParts {
	if !supportsExpressionTQ4(len(unit)) {
		return expressionTQ4QueryParts{}
	}
	q := make([]float32, len(unit))
	expressionTQ4RotationFor(len(unit)).rotate(q, unit, 1/float32(math.Sqrt(float64(len(unit)))))
	parts := make([]float32, len(q))
	half := len(q) / 2
	for i := range half {
		x, y := q[2*i], q[2*i+1]
		if math.IsInf(float64(x), 0) || math.IsNaN(float64(x)) || math.IsInf(float64(y), 0) || math.IsNaN(float64(y)) {
			return expressionTQ4QueryParts{}
		}
		parts[i], parts[i+half] = x, y
	}
	return expressionTQ4QueryParts{parts[:half:half], parts[half:]}
}

var expressionTQ4ScoreDot = expressionTQ4ScoreDotScalar
var expressionTQ4PackedDot = expressionTQ4PackedDotScalar

func (c *expressionTQ4Code) score(q expressionTQ4QueryParts) float32 {
	// The query is scaled by 1/sqrt(d); do not renormalize the
	// reconstructed row for relevance.
	return expressionTQ4ScoreDot(c.packed, q.even, q.odd)
}

func expressionTQ4ScoreDotScalar(packed []byte, evens, odds []float32) float32 {
	var even, odd float32
	evens, odds = evens[:len(packed)], odds[:len(packed)]
	for i, v := range packed {
		even += evens[i] * expressionTQ4Levels[v&15]
		odd += odds[i] * expressionTQ4Levels[v>>4]
	}
	return even + odd
}

func (c *expressionTQ4Code) cosine(other *expressionTQ4Code) float64 {
	return float64(expressionTQ4PackedDot(c.packed, other.packed)) * float64(c.invNorm) * float64(other.invNorm)
}

func expressionTQ4PackedDotScalar(a, b []byte) float32 {
	var low, high float32
	b = b[:len(a)]
	for i, v := range a {
		w := b[i]
		low += expressionTQ4Products[(v&15)<<4|(w&15)]
		high += expressionTQ4Products[(v&240)|(w>>4)]
	}
	return low + high
}
