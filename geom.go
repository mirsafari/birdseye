package birdseye

import (
	"fmt"
	"math"
	"slices"

	"github.com/mirsafari/birdseye/internal/detmath"
)

// ring is a closed outline without its closing point: the edge from the
// last point runs back to the first. cut[i] marks the edge from pts[i] to
// the next point as one a tile edge made, not one the building has: it
// gets no wall and no outline, so a footprint split between two tiles
// draws no seam.
type ring struct {
	pts []point
	cut []bool
}

func (r ring) hasCut() bool { return slices.Contains(r.cut, true) }

// area is the signed area of the points as a ring: positive when they run
// counter-clockwise with y pointing north. In tile units, where y points
// down, it is positive for an exterior ring of the tile format (clockwise
// on screen) and negative for a hole.
func area[P point | tpoint](pts []P) float64 {
	var s float64
	n := len(pts)
	for i := range pts {
		a, b := point(pts[i]), point(pts[(i+1)%n])
		s += float64(a.x*b.y) - float64(b.x*a.y)
	}
	return float64(s / 2)
}

// reverse turns the ring to run the other way, in place, its cut flags
// following their edges: the edge from pts[i] to the next point was the
// one from pts[n-2-i] to pts[n-1-i], so the flags are reversed and then
// moved one place back.
func (r ring) reverse() {
	slices.Reverse(r.pts)
	if n := len(r.cut); n > 1 {
		slices.Reverse(r.cut)
		first := r.cut[0]
		copy(r.cut, r.cut[1:])
		r.cut[n-1] = first
	}
}

// northOf cuts the ring to the ground at or north of the line y (a
// half-plane, so Sutherland and Hodgman's algorithm is exact), marking the
// edges the cut makes as cut edges: no wall, no outline. ok is false when
// nothing is left. A ring wholly north of the line comes back as it is.
func (r ring) northOf(y float64) (out ring, ok bool) {
	south := false
	for _, p := range r.pts {
		if p.y < y {
			south = true
			break
		}
	}
	if !south {
		return r, true
	}
	n := len(r.pts)
	for i, a := range r.pts {
		b := r.pts[(i+1)%n]
		cross := func() point { return point{a.x + (b.x-a.x)*(y-a.y)/(b.y-a.y), y} }
		switch ia, ib := a.y >= y, b.y >= y; {
		case ia && ib:
			out.pts, out.cut = append(out.pts, a), append(out.cut, r.cut[i])
		case ia && !ib: // leaving: the next edge runs along the line
			out.pts, out.cut = append(out.pts, a, cross()), append(out.cut, r.cut[i], true)
		case !ia && ib: // coming back: the rest of this edge
			out.pts, out.cut = append(out.pts, cross()), append(out.cut, r.cut[i])
		}
	}
	return out, len(out.pts) >= 3
}

// cutEps is how near two points on a tile edge count as on one line, in
// metres: the two tiles place their shared edge a few nanometres apart.
const cutEps = 1e-3

// contains reports whether p lies inside the ring (even-odd).
func contains(pts []point, p point) bool {
	in := false
	n := len(pts)
	for i := range pts {
		a, b := pts[i], pts[(i+1)%n]
		if (a.y > p.y) != (b.y > p.y) && p.x < (b.x-a.x)*(p.y-a.y)/(b.y-a.y)+a.x {
			in = !in
		}
	}
	return in
}

// centroid is the mean of the points, which is enough to tell whether a
// footprint stands inside the disc.
func centroid(pts []point) point {
	var c point
	for _, p := range pts {
		c.x += p.x
		c.y += p.y
	}
	n := float64(len(pts))
	return point{c.x / n, c.y / n}
}

// openRing drops a closed path's repeated last point.
func openRing(pts []tpoint) []tpoint {
	if n := len(pts); n > 1 && pts[0] == pts[n-1] {
		return pts[:n-1]
	}
	return pts
}

// sideEps is how near a side of the tile's square a point counts as on
// it, in tile units.
const sideEps = 1e-6

// clipRect clips a ring in tile units to the square [0, size]² and marks
// the edges the clip made along the square's sides as cut. Most rings
// stand wholly inside their tile: those are not clipped at all, which is
// where a drawing spent a third of what it allocated.
func clipRect(pts []tpoint, size float64) (out []tpoint, cut []bool) {
	if !insideSquare(pts, size) {
		return clipSides(pts, size)
	}
	if out = dedupe(pts); len(out) < 3 {
		return nil, nil
	}
	return out, make([]bool, len(out))
}

// insideSquare reports whether no point is outside the square, its sides
// included: the ring then has nothing to clip, and an edge of it along a
// side is a wall the building has there, not one a tile edge made (the
// footprint does not go on into the next tile, whose copy of it, in its
// buffer, clips to nothing).
func insideSquare(pts []tpoint, size float64) bool {
	for _, p := range pts {
		if !(p.x >= 0 && p.x <= size && p.y >= 0 && p.y <= size) {
			return false
		}
	}
	return true
}

// clipSides is clipRect for a ring that crosses a side of the square
// (Sutherland and Hodgman's algorithm, exact for a convex window). The
// edges it marks cut are the ones the clip made: along a side, from where
// the ring left the square to where it came back in. A concave ring cut
// into several pieces comes back as one ring joined by zero-width bridges
// along the side, which are such edges too, so they draw nothing. An
// edge of the ring's own that lies on a side is a wall the building has
// there, as it is for a ring inside the square: every edge on a side was
// a cut, so an L whose one wing crossed a side and whose other ended on
// another side lost the wall at that end, in both tiles.
func clipSides(pts []tpoint, size float64) (out []tpoint, cut []bool) {
	in := func(k int, p tpoint) bool {
		switch k {
		case 0:
			return p.x >= 0
		case 1:
			return p.x <= size
		case 2:
			return p.y >= 0
		}
		return p.y <= size
	}
	at := func(a, b tpoint, t float64) tpoint {
		return tpoint{a.x + float64((b.x-a.x)*t), a.y + float64((b.y-a.y)*t)}
	}
	cross := func(k int, a, b tpoint) tpoint {
		var p tpoint
		switch k {
		case 0:
			p = at(a, b, a.x/(a.x-b.x))
			p.x = 0
		case 1:
			p = at(a, b, (a.x-size)/(a.x-b.x))
			p.x = size
		case 2:
			p = at(a, b, a.y/(a.y-b.y))
			p.y = 0
		default:
			p = at(a, b, (a.y-size)/(a.y-b.y))
			p.y = size
		}
		return p
	}
	// made[i] says the edge into poly[i], from the point before it, is
	// one the clip made. The ring's own edges are not.
	poly, made := pts, make([]bool, len(pts))
	var bufs [2]struct {
		pts  []tpoint
		made []bool
	}
	for k := range 4 {
		if len(poly) == 0 {
			return nil, nil
		}
		dst := &bufs[k%2]
		dst.pts, dst.made = dst.pts[:0], dst.made[:0]
		m := len(poly)
		for i, b := range poly {
			a := poly[(i+m-1)%m]
			switch ia, ib := in(k, a), in(k, b); {
			case ia && ib:
				dst.pts, dst.made = append(dst.pts, b), append(dst.made, made[i])
			case ia && !ib: // leaving: the part of this edge up to the side
				dst.pts, dst.made = append(dst.pts, cross(k, a, b)), append(dst.made, made[i])
			case !ia && ib: // coming back: along the side from where it left, then the rest of this edge
				dst.pts, dst.made = append(dst.pts, cross(k, a, b), b), append(dst.made, true, made[i])
			}
		}
		poly, made = dst.pts, dst.made
	}
	// Repeated points go, as dedupe drops them: the edge into a repeated
	// point has no length, and the one after it keeps its own mark.
	out = make([]tpoint, 0, len(poly))
	into := make([]bool, 0, len(poly)) // into[i]: the edge into out[i] was made
	for i, p := range poly {
		if i > 0 && p == out[len(out)-1] {
			continue
		}
		out, into = append(out, p), append(into, made[i])
	}
	for len(out) > 1 && out[0] == out[len(out)-1] {
		into[0] = into[len(into)-1] // the last edge now runs into the first point
		out, into = out[:len(out)-1], into[:len(into)-1]
	}
	// What is left of a footprint that only touches the square, a line
	// along its side, is nothing.
	if len(out) < 3 || math.Abs(area(out)) < sideEps {
		return nil, nil
	}
	n := len(out)
	cut = make([]bool, n)
	for i := range cut {
		cut[i] = into[(i+1)%n]
	}
	return out, cut
}

// dedupe drops repeated consecutive points, the closing one included.
func dedupe[P point | tpoint](pts []P) []P {
	out := make([]P, 0, len(pts))
	for i, p := range pts {
		if i > 0 && p == out[len(out)-1] {
			continue
		}
		out = append(out, p)
	}
	for len(out) > 1 && out[0] == out[len(out)-1] {
		out = out[:len(out)-1]
	}
	return out
}

// clipConvex clips a ring to a convex window whose points run counter-
// clockwise, counting its work in cut (clipPolygon).
func clipConvex(pts []point, window []point, cut *work) ([]point, error) {
	m := len(window)
	side := func(k int, p point) float64 {
		e0, e1 := window[k], window[(k+1)%m]
		return float64((e1.x-e0.x)*(p.y-e0.y)) - float64((e1.y-e0.y)*(p.x-e0.x))
	}
	in := func(k int, p point) bool { return side(k, p) >= 0 }
	cross := func(k int, a, b point) point {
		da, db := side(k, a), side(k, b)
		t := da / (da - db)
		return point{a.x + float64((b.x-a.x)*t), a.y + float64((b.y-a.y)*t)}
	}
	clipped, err := clipPolygon(pts, m, in, cross, cut)
	if err != nil {
		return nil, err
	}
	if out := dedupe(clipped); len(out) >= 3 {
		return out, nil
	}
	return nil, nil
}

// clipPolygon is Sutherland and Hodgman's algorithm, exact for a convex
// window: it clips a ring to n half-planes in turn, plane k keeping the
// points in(k, p) says are in, and cross(k, a, b) is where the edge from a
// to b crosses it. Its two buffers take turns, so a clip allocates twice
// however many planes it has (the disc has 96); the ring it returns is in
// one of them, for the caller to copy (dedupe does).
//
// A pass can add a point for every one it is given (a corner of the
// window for every edge that comes back into it), so a ring that laps the
// window again and again grows by the window's corners each lap: a park
// of 240,000 laps in a tile of 7 KB grew to 189 MB of picture. Each pass
// is counted in cut, as the points it reads, before it runs, and a ring
// grown past maxCutRing points is ErrTooComplex: what a clip holds stays
// within twice that, and what it does within cut's bound.
func clipPolygon[P point | tpoint](pts []P, n int, in func(k int, p P) bool, cross func(k int, a, b P) P, cut *work) ([]P, error) {
	var bufs [2][]P
	out := pts
	for k := range n {
		if len(out) == 0 {
			return nil, nil
		}
		if len(out) > maxCutRing {
			return nil, fmt.Errorf("%w: a ring of more than %d points cut to the disc", ErrTooComplex, maxCutRing)
		}
		if err := cut.add(len(out)); err != nil {
			return nil, err
		}
		src, dst := out, bufs[k%2][:0]
		if dst == nil {
			dst = make([]P, 0, len(src)+8)
		}
		m := len(src)
		for i := range src {
			a, b := src[(i+m-1)%m], src[i]
			ia, ib := in(k, a), in(k, b)
			switch {
			case ia && ib:
				dst = append(dst, b)
			case ia && !ib:
				dst = append(dst, cross(k, a, b))
			case !ia && ib:
				dst = append(dst, cross(k, a, b), b)
			}
		}
		bufs[k%2], out = dst, dst
	}
	return out, nil
}

// maxCutRing is the most points a ring may grow to while it is cut to the
// disc. A ring decodes from at most maxScenePoints, and a real one grows
// by a few of the disc's corners at most.
const maxCutRing = maxScenePoints

// pieces collects what clipping leaves of a line: the parts of its
// segments that survive, joined into a piece for as long as each starts
// where the one before it ended. The piece being collected grows in one
// buffer, reused from piece to piece, and each piece is kept as a copy
// of its own length: a piece sized for the rest of the line, as it was,
// made a line that leaves and re-enters the window N times cost N² points
// (a gigabyte for a road of 16,000 points zigzagging over a tile's side).
type pieces[P point | tpoint] struct {
	out [][]P
	cur []P
}

// add takes the part from a to b of the line's next segment. cutShort
// says the part ends before the segment does: the piece ends with it.
func (c *pieces[P]) add(a, b P, cutShort bool) {
	if len(c.cur) == 0 || c.cur[len(c.cur)-1] != a {
		c.gap()
		c.cur = append(c.cur, a)
	}
	c.cur = append(c.cur, b)
	if cutShort {
		c.gap()
	}
}

// gap ends the piece being collected, for a segment of which nothing
// survives; a piece is at least one part.
func (c *pieces[P]) gap() {
	if len(c.cur) > 1 {
		c.out = append(c.out, slices.Clone(c.cur))
	}
	c.cur = c.cur[:0]
}

// done is the pieces collected.
func (c *pieces[P]) done() [][]P {
	c.gap()
	return c.out
}

// clipLineRect cuts a line in tile units to the square [0, size]², which
// may leave several pieces.
func clipLineRect(pts []tpoint, size float64) [][]tpoint {
	var kept pieces[tpoint]
	for i := 0; i+1 < len(pts); i++ {
		a, b := pts[i], pts[i+1]
		t0, t1, ok := liangBarsky(a, b, size)
		if !ok {
			kept.gap()
			continue
		}
		kept.add(lerp(a, b, t0), lerp(a, b, t1), t1 < 1)
	}
	return kept.done()
}

func liangBarsky(a, b tpoint, size float64) (t0, t1 float64, ok bool) {
	t0, t1 = 0, 1
	dx, dy := b.x-a.x, b.y-a.y
	for _, c := range [4][2]float64{{-dx, a.x}, {dx, size - a.x}, {-dy, a.y}, {dy, size - a.y}} {
		p, q := c[0], c[1]
		if p == 0 {
			if q < 0 {
				return 0, 0, false
			}
			continue
		}
		r := q / p
		if p < 0 {
			if r > t1 {
				return 0, 0, false
			}
			t0 = max(t0, r)
		} else {
			if r < t0 {
				return 0, 0, false
			}
			t1 = min(t1, r)
		}
	}
	return t0, t1, t0 < t1
}

// clipLineCircle cuts a line in metres to the circle of the given radius
// around the pin.
func clipLineCircle(pts []point, radius float64) [][]point {
	var kept pieces[point]
	r2 := float64(radius * radius)
	for i := 0; i+1 < len(pts); i++ {
		a, b := pts[i], pts[i+1]
		dx, dy := b.x-a.x, b.y-a.y
		A := float64(dx*dx) + float64(dy*dy)
		B := 2 * (float64(a.x*dx) + float64(a.y*dy))
		C := float64(a.x*a.x) + float64(a.y*a.y) - r2
		if A == 0 {
			continue
		}
		disc := float64(B*B) - float64(4*A*C)
		if disc <= 0 {
			kept.gap()
			continue
		}
		s := math.Sqrt(disc)
		t0, t1 := max(0, (-B-s)/(2*A)), min(1, (-B+s)/(2*A))
		if t0 >= t1 {
			kept.gap()
			continue
		}
		kept.add(lerp(a, b, t0), lerp(a, b, t1), t1 < 1)
	}
	return kept.done()
}

// lerp is the point a fraction t of the way from a to b: a and b
// themselves at 0 and 1, where a + (b-a)*1 can miss b in its last bit, so
// that the part of the next segment, which starts at b, joins the piece
// this part ends (pieces.add compares the points exactly). A line wholly
// inside the circle came back as hundreds of pieces of one or two
// segments.
func lerp[P point | tpoint](a, b P, t float64) P {
	switch t {
	case 0:
		return a
	case 1:
		return b
	}
	pa, pb := point(a), point(b)
	return P(point{pa.x + float64((pb.x-pa.x)*t), pa.y + float64((pb.y-pa.y)*t)})
}

// disc is the drawn disc: the ground under it is a polygon of
// discSegments sides around the pin, the window ground polygons are cut
// to, and lines stop just inside it, at the polygon's inscribed circle.
type disc struct {
	radius  float64
	polygon []point // counter-clockwise, its corners on the circle
	inner   float64 // the inscribed circle's radius
}

func newDisc(radius float64) disc {
	d := disc{radius: radius, polygon: make([]point, discSegments), inner: radius * detmath.Cos(math.Pi/discSegments)}
	for k := range d.polygon {
		a := 2 * math.Pi * float64(k) / float64(discSegments)
		d.polygon[k] = point{radius * detmath.Cos(a), radius * detmath.Sin(a)}
	}
	return d
}

// within reports whether every point is inside the inscribed circle, and
// so inside every side of the polygon, with a margin far wider than the
// side test's rounding.
func (d disc) within(pts []point) bool {
	r2 := d.inner * d.inner * (1 - 1e-9)
	for _, p := range pts {
		if float64(p.x*p.x)+float64(p.y*p.y) >= r2 {
			return false
		}
	}
	return true
}

// bbox is the points' bounding box.
func bbox[P point | tpoint](pts []P) (lo, hi P) {
	l, h := point{math.Inf(1), math.Inf(1)}, point{math.Inf(-1), math.Inf(-1)}
	for _, q := range pts {
		p := point(q)
		l.x, l.y = min(l.x, p.x), min(l.y, p.y)
		h.x, h.y = max(h.x, p.x), max(h.y, p.y)
	}
	return P(l), P(h)
}

// misses reports whether the points' box lies wholly outside the circle
// of radius r around the pin, with a margin: nothing of them can reach a
// window inside that circle, and every point clipping leaves lies in
// their box (what Sutherland and Hodgman's algorithm keeps lies in the
// convex hull of what it is given).
func misses(pts []point, r float64) bool {
	lo, hi := bbox(pts)
	// The box's point nearest the pin.
	nx, ny := max(lo.x, min(0, hi.x)), max(lo.y, min(0, hi.y))
	return float64(nx*nx)+float64(ny*ny) > r*r*(1+1e-9)
}

// clip cuts a ground ring to the polygon, counting its work in cut. A
// ring wholly inside comes back as clipping would give it (every point
// kept, in order) without the 96 passes, and one wholly outside the
// circle as nothing.
func (d disc) clip(pts []point, cut *work) ([]point, error) {
	if err := cut.add(len(pts)); err != nil {
		return nil, err
	}
	switch {
	case misses(pts, d.radius):
		return nil, nil
	case d.within(pts):
		if out := dedupe(pts); len(out) >= 3 {
			return out, nil
		}
		return nil, nil
	}
	return clipConvex(pts, d.polygon, cut)
}

// cutLine cuts a ground line to the inscribed circle, counting its work
// in cut; a line whose box misses the circle leaves nothing.
func (d disc) cutLine(pts []point, cut *work) ([][]point, error) {
	if err := cut.add(len(pts)); err != nil {
		return nil, err
	}
	if misses(pts, d.inner) {
		return nil, nil
	}
	return clipLineCircle(pts, d.inner), nil
}
