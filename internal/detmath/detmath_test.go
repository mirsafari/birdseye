package detmath

import (
	"math"
	"math/rand/v2"
	"testing"
)

// ulps is how many representable numbers lie between a and b.
func ulps(a, b float64) float64 {
	if a == b {
		return 0
	}
	if math.Signbit(a) != math.Signbit(b) {
		return math.Inf(1)
	}
	return math.Abs(float64(int64(math.Float64bits(a)) - int64(math.Float64bits(b))))
}

// TestFunctionsAgreeWithPackageMath: each function is within a few units
// in the last place of package math's over the arguments the picture
// gives it, and keeps its special cases.
func TestFunctionsAgreeWithPackageMath(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	cases := []struct {
		name     string
		got      func(float64, float64) float64
		want     func(float64, float64) float64
		x, y     func() float64
		maxUlps  float64
		absolute float64 // results this near zero are judged by absolute error
	}{
		{"Sin", func(x, _ float64) float64 { return Sin(x) }, func(x, _ float64) float64 { return math.Sin(x) },
			func() float64 { return (r.Float64()*2 - 1) * 8 }, nil, 4, 1e-16},
		{"Cos", func(x, _ float64) float64 { return Cos(x) }, func(x, _ float64) float64 { return math.Cos(x) },
			func() float64 { return (r.Float64()*2 - 1) * 8 }, nil, 4, 1e-16},
		{"Tan", func(x, _ float64) float64 { return Tan(x) }, func(x, _ float64) float64 { return math.Tan(x) },
			func() float64 { return r.Float64() * 1.5 }, nil, 8, 1e-16},
		{"Atan", func(x, _ float64) float64 { return Atan(x) }, func(x, _ float64) float64 { return math.Atan(x) },
			func() float64 { return (r.Float64()*2 - 1) * math.Pow(10, r.Float64()*8-4) }, nil, 4, 0},
		{"Atan2", Atan2, math.Atan2,
			func() float64 { return (r.Float64()*2 - 1) * 2000 }, func() float64 { return (r.Float64()*2 - 1) * 2000 }, 4, 0},
		{"Log", func(x, _ float64) float64 { return Log(x) }, func(x, _ float64) float64 { return math.Log(x) },
			func() float64 { return math.Pow(10, r.Float64()*20-10) }, nil, 4, 1e-16},
		{"Hypot", Hypot, math.Hypot,
			func() float64 { return (r.Float64()*2 - 1) * 1e4 }, func() float64 { return (r.Float64()*2 - 1) * 1e4 }, 2, 0},
	}
	for _, c := range cases {
		worst := 0.0
		for range 200000 {
			x, y := c.x(), 0.0
			if c.y != nil {
				y = c.y()
			}
			got, want := c.got(x, y), c.want(x, y)
			if math.Abs(want) < c.absolute && math.Abs(got-want) <= c.absolute {
				continue
			}
			if u := ulps(got, want); u > worst {
				worst = u
				if u > c.maxUlps {
					t.Fatalf("%s(%v, %v) = %v, math says %v: %v units in the last place", c.name, x, y, got, want, u)
				}
			}
		}
		t.Logf("%s: at most %v units in the last place from package math", c.name, worst)
	}

	special := []struct {
		name      string
		got, want float64
	}{
		{"Sin(0)", Sin(0), 0}, {"Cos(0)", Cos(0), 1}, {"Atan(0)", Atan(0), 0}, {"Atan(+Inf)", Atan(math.Inf(1)), math.Pi / 2},
		{"Atan2(0, 0)", Atan2(0, 0), 0}, {"Atan2(1, 0)", Atan2(1, 0), math.Pi / 2}, {"Atan2(-1, 0)", Atan2(-1, 0), -math.Pi / 2},
		{"Atan2(0, -1)", Atan2(0, -1), math.Pi}, {"Log(1)", Log(1), 0}, {"Log(0)", Log(0), math.Inf(-1)},
		{"Log(+Inf)", Log(math.Inf(1)), math.Inf(1)}, {"Hypot(3, 4)", Hypot(3, 4), 5},
	}
	for _, s := range special {
		if s.got != s.want {
			t.Errorf("%s = %v, want %v", s.name, s.got, s.want)
		}
	}
	for _, v := range []float64{Sin(math.NaN()), Sin(math.Inf(1)), Cos(math.Inf(-1)), Atan(math.NaN()), Atan2(math.NaN(), 1), Log(-1), Log(math.NaN())} {
		if !math.IsNaN(v) {
			t.Errorf("a special case gave %v, want NaN", v)
		}
	}
}
