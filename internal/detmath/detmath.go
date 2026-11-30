// Package detmath is the few functions of package math the picture needs,
// computed so that every architecture gets the same bits.
//
// Go may fuse a multiplication and an addition into one instruction
// (FMA), rounding once where the separate operations round twice, and it
// does on arm64 but not on amd64; package math's Sin, Cos, Tan, Atan2,
// Log and Hypot are, besides, assembly on some architectures. Their
// results differ in the last bit between a Mac and a Linux server, and a
// last bit is enough to move a point across a clipping line or a vote
// across a threshold: the same tiles drew different SVG bytes. Here every
// product that is added to is rounded first, by an explicit conversion
// (the Go specification's way to forbid the fusion), and the rest is
// basic arithmetic, which IEEE 754 defines bit for bit, and math.Sqrt,
// math.Round and math.Frexp, which are exact.
//
// The functions are accurate to a few units in the last place over the
// arguments the picture gives them: angles within a few turns, positive
// logarithms, distances far from overflow.
package detmath

import "math"

// Pi/2 in three parts of 33 bits (the first two) for reducing an angle:
// a multiple of a part, up to 2²⁰ of them, is exact.
const (
	pio2a     = 1.57079632673412561417e+00
	pio2b     = 6.07710050630396597660e-11
	pio2c     = 2.02226624871116645580e-21
	twoOverPi = 6.36619772367581382433e-01
)

// reduce is r in about [-π/4, π/4] and the quadrant q (0 to 3) with
// x = k·π/2 + r and q = k mod 4.
func reduce(x float64) (r float64, q int) {
	k := math.Round(x * twoOverPi)
	r = x - float64(k*pio2a)
	r -= float64(k * pio2b)
	r -= float64(k * pio2c)
	return r, int(k) & 3
}

// sinTaylor and cosTaylor are sine and cosine on [-π/4, π/4], by their
// Taylor series to the term after which every term is below a
// hundredth of a unit in the last place.
func sinTaylor(r float64) float64 {
	z := float64(r * r)
	p := -1.0 / 355687428096000 // -1/17!
	p = float64(p*z) + 1.0/1307674368000
	p = float64(p*z) - 1.0/6227020800
	p = float64(p*z) + 1.0/39916800
	p = float64(p*z) - 1.0/362880
	p = float64(p*z) + 1.0/5040
	p = float64(p*z) - 1.0/120
	p = float64(p*z) + 1.0/6
	return r - float64(float64(r*z)*p)
}

func cosTaylor(r float64) float64 {
	z := float64(r * r)
	p := 1.0 / 20922789888000 // 1/16!
	p = float64(p*z) - 1.0/87178291200
	p = float64(p*z) + 1.0/479001600
	p = float64(p*z) - 1.0/3628800
	p = float64(p*z) + 1.0/40320
	p = float64(p*z) - 1.0/720
	p = float64(p*z) + 1.0/24
	p = float64(p*z) - 1.0/2
	return 1 + float64(z*p)
}

// Sin is the sine of x, in radians.
func Sin(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return math.NaN()
	}
	r, q := reduce(x)
	switch q {
	case 0:
		return sinTaylor(r)
	case 1:
		return cosTaylor(r)
	case 2:
		return -sinTaylor(r)
	}
	return -cosTaylor(r)
}

// Cos is the cosine of x, in radians.
func Cos(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return math.NaN()
	}
	r, q := reduce(x)
	switch q {
	case 0:
		return cosTaylor(r)
	case 1:
		return -sinTaylor(r)
	case 2:
		return -cosTaylor(r)
	}
	return sinTaylor(r)
}

// Tan is the tangent of x, in radians.
func Tan(x float64) float64 { return Sin(x) / Cos(x) }

const (
	sqrt3 = 1.73205080756887729353
	tan15 = 0.26794919243112270647 // tan(π/12) = 2 - √3
)

// Atan is the arctangent of x, in radians.
func Atan(x float64) float64 {
	switch {
	case math.IsNaN(x):
		return x
	case x < 0:
		return -Atan(-x)
	case x > 1:
		return math.Pi/2 - Atan(1/x)
	case x > tan15: // atan x = π/6 + atan t, t = (x√3 - 1)/(x + √3), |t| ≤ tan(π/12)
		return math.Pi/6 + atanTaylor((float64(x*sqrt3)-1)/(x+sqrt3))
	}
	return atanTaylor(x)
}

// atanTaylor is the arctangent on [-tan(π/12), tan(π/12)], by its series
// to the term after which every term is below a hundredth of a unit in
// the last place.
func atanTaylor(t float64) float64 {
	z := float64(t * t)
	p := atanCoefficients[0]
	for _, c := range atanCoefficients[1:] {
		p = float64(p*z) + c
	}
	return t + float64(float64(t*z)*p)
}

// atanCoefficients are the series' (-1)^k/(2k+1), from k = 14 down to 1.
var atanCoefficients = [...]float64{
	1.0 / 29, -1.0 / 27, 1.0 / 25, -1.0 / 23, 1.0 / 21, -1.0 / 19, 1.0 / 17,
	-1.0 / 15, 1.0 / 13, -1.0 / 11, 1.0 / 9, -1.0 / 7, 1.0 / 5, -1.0 / 3,
}

// Atan2 is the angle of (x, y) from the positive x axis, in radians, in
// [-π, π], as math.Atan2.
func Atan2(y, x float64) float64 {
	switch {
	case math.IsNaN(x) || math.IsNaN(y):
		return math.NaN()
	case x > 0:
		return Atan(y / x)
	case x < 0 && y >= 0:
		return Atan(y/x) + math.Pi
	case x < 0:
		return Atan(y/x) - math.Pi
	case y > 0:
		return math.Pi / 2
	case y < 0:
		return -math.Pi / 2
	}
	return 0
}

// ln 2 in two parts: a multiple of the first, up to 2¹¹ of it, is exact.
const (
	ln2hi = 6.93147180369123816490e-01
	ln2lo = 1.90821492927058770002e-10
)

// Log is the natural logarithm of x.
func Log(x float64) float64 {
	switch {
	case math.IsNaN(x) || x < 0:
		return math.NaN()
	case x == 0:
		return math.Inf(-1)
	case math.IsInf(x, 1):
		return x
	}
	f, e := math.Frexp(x) // x = f·2^e, f in [½, 1)
	if f < math.Sqrt2/2 {
		f, e = 2*f, e-1
	}
	// log f = 2 atanh s, s = (f-1)/(f+1), |s| ≤ 3 - 2√2 = 0.1716,
	// to the term after which every term is below a hundredth of a unit
	// in the last place.
	s := (f - 1) / (f + 1)
	z := float64(s * s)
	p := logCoefficients[0]
	for _, c := range logCoefficients[1:] {
		p = float64(p*z) + c
	}
	logf := float64(2 * s * p)
	fe := float64(e)
	return float64(fe*ln2hi) + (float64(fe*ln2lo) + logf)
}

// logCoefficients are the series' 1/(2k+1), from k = 12 down to 0.
var logCoefficients = [...]float64{
	1.0 / 25, 1.0 / 23, 1.0 / 21, 1.0 / 19, 1.0 / 17, 1.0 / 15, 1.0 / 13,
	1.0 / 11, 1.0 / 9, 1.0 / 7, 1.0 / 5, 1.0 / 3, 1,
}

// Hypot is √(x²+y²), for x and y far from overflow.
func Hypot(x, y float64) float64 { return math.Sqrt(float64(x*x) + float64(y*y)) }
