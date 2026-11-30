package birdseye

import (
	"cmp"
	"container/heap"
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/mirsafari/birdseye/internal/detmath"
)

// order sorts the prisms back to front for the painter, and returns how
// many cycles it had to break. Its work is bounded (maxOrderWork) and it
// looks at the context as it goes: prisms whose azimuths all overlap make
// every pair one to look at, and a pair's rays cross every edge of both
// footprints, so a footprint of many points makes each of its pairs
// cost as much.
//
// Two prisms can only hide one another where their azimuths, seen from
// the camera's foot, overlap. There three rays are cast along the ground
// and the footprint each ray reaches first votes for being in front. The
// pairs make a graph, sorted topologically with the farthest prism first
// among those free to go; a cycle (rare: two wings of one building around
// another) is broken by releasing the farthest prism left.
func order(ctx context.Context, prisms []*prism, foot point) (int, error) {
	n := len(prisms)
	for _, p := range prisms {
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, q := range p.outer.pts {
			a := detmath.Atan2(q.x-foot.x, q.y-foot.y)
			lo, hi = min(lo, a), max(hi, a)
		}
		p.az0, p.az1 = lo, hi
		c := centroid(p.outer.pts)
		p.dist = detmath.Hypot(c.x-foot.x, c.y-foot.y)
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return cmp.Compare(prisms[a].az0, prisms[b].az0) })

	after := make([][]int, n) // after[i]: the prisms drawn after i
	indeg := make([]int, n)
	work, looked := 0, 0
	for k, i := range idx {
		pi := prisms[i]
		for _, j := range idx[k+1:] {
			pj := prisms[j]
			if pj.az0 >= pi.az1 {
				break
			}
			if work += len(pi.outer.pts) + len(pj.outer.pts); work > maxOrderWork {
				return 0, fmt.Errorf("%w: more than %d footprint points to order", ErrTooComplex, maxOrderWork)
			}
			if work-looked >= orderCheckEvery {
				looked = work
				if err := ctx.Err(); err != nil {
					return 0, err
				}
			}
			lo, hi := max(pi.az0, pj.az0), min(pi.az1, pj.az1)
			if hi-lo < 1e-5 {
				continue
			}
			votes := 0
			for _, t := range [3]float64{0.25, 0.5, 0.75} {
				az := lo + float64((hi-lo)*t)
				ti, oki := rayHit(foot, az, pi.outer.pts)
				tj, okj := rayHit(foot, az, pj.outer.pts)
				if !oki || !okj || math.Abs(ti-tj) < 1e-6 {
					continue
				}
				if ti < tj {
					votes++
				} else {
					votes--
				}
			}
			switch {
			case votes > 0: // i is in front: j goes first
				after[j] = append(after[j], i)
				indeg[i]++
			case votes < 0:
				after[i] = append(after[i], j)
				indeg[j]++
			}
		}
	}

	ready := &farthest{prisms: prisms}
	for i := range prisms {
		if indeg[i] == 0 {
			heap.Push(ready, i)
		}
	}
	done := make([]bool, n)
	out := make([]*prism, 0, n)
	cycles := 0
	var left *farthest // every prism not yet drawn, for breaking cycles; made at the first
	for len(out) < n {
		if ready.Len() == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if left == nil {
				left = &farthest{prisms: prisms, items: make([]int, n)}
				for i := range left.items {
					left.items[i] = i
				}
				heap.Init(left)
			}
			best := left.farthestLeft(done)
			indeg[best] = 0
			heap.Push(ready, best)
			cycles++
		}
		i := heap.Pop(ready).(int)
		if done[i] {
			continue
		}
		done[i] = true
		out = append(out, prisms[i])
		for _, j := range after[i] {
			indeg[j]--
			if indeg[j] == 0 && !done[j] {
				heap.Push(ready, j)
			}
		}
	}
	copy(prisms, out)
	return cycles, nil
}

// maxOrderWork is the most work order does, counted as the points of the
// two footprints of every pair it looks at (each pair casts three rays
// across both). The drawing that does most in Croatia does 2.4 million
// (central Zagreb at WidestRadius). While only the pairs were counted, a
// hostile footprint of 400,000 points paired with 2,048 others took 2.9
// seconds past a 50 ms deadline, and below 1,024 pairs the context was
// never looked at.
const maxOrderWork = 1 << 25

// orderCheckEvery is how much of order's work goes between two looks at
// the context: some tens of microseconds.
const orderCheckEvery = 1 << 14

// rayHit is the ground distance from the foot at which a ray of the given
// azimuth (clockwise from north) first crosses the ring.
func rayHit(foot point, az float64, pts []point) (float64, bool) {
	dx, dy := detmath.Sin(az), detmath.Cos(az)
	best, ok := 0.0, false
	n := len(pts)
	for i := range pts {
		a, b := pts[i], pts[(i+1)%n]
		x1, y1 := a.x-foot.x, a.y-foot.y
		ex, ey := b.x-a.x, b.y-a.y
		den := float64(dx*ey) - float64(dy*ex)
		if math.Abs(den) < 1e-12 {
			continue
		}
		t := (float64(x1*ey) - float64(y1*ex)) / den
		u := (float64(x1*dy) - float64(y1*dx)) / den
		if t > 0 && u >= 0 && u <= 1 && (!ok || t < best) {
			best, ok = t, true
		}
	}
	return best, ok
}

// farthestLeft takes the farthest prism not yet done off the heap: the
// one a cycle is broken at. Each prism leaves the heap once, so breaking
// every cycle costs n log n, where looking at every prism left at each
// break cost n² when the cycles were many.
func (h *farthest) farthestLeft(done []bool) int {
	for {
		if i := heap.Pop(h).(int); !done[i] {
			return i
		}
	}
}

// farthest is a heap of prism indexes, the farthest from the camera on
// top; ties go to the lower index, so the order is deterministic.
type farthest struct {
	prisms []*prism
	items  []int
}

func (h *farthest) Len() int { return len(h.items) }
func (h *farthest) Less(a, b int) bool {
	pa, pb := h.prisms[h.items[a]], h.prisms[h.items[b]]
	if pa.dist != pb.dist {
		return pa.dist > pb.dist
	}
	return h.items[a] < h.items[b]
}
func (h *farthest) Swap(a, b int) { h.items[a], h.items[b] = h.items[b], h.items[a] }
func (h *farthest) Push(x any)    { h.items = append(h.items, x.(int)) }
func (h *farthest) Pop() any {
	n := len(h.items)
	x := h.items[n-1]
	h.items = h.items[:n-1]
	return x
}
