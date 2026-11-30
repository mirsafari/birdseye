package birdseye

import (
	"bytes"
	"compress/gzip"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// fixtures and places are birdseyetest's, read from its directory: these
// tests see the unexported code, so they cannot import birdseyetest, which
// imports this package.
var (
	fixtures = DirTiles("birdseyetest/fixtures/tiles")
	places   = func() []struct {
		Name string
		Pin  Pin
	} {
		data, err := os.ReadFile("birdseyetest/fixtures/places.json")
		if err != nil {
			panic(err)
		}
		var raw []struct {
			Name     string
			Lat, Lng float64
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			panic(err)
		}
		out := make([]struct {
			Name string
			Pin  Pin
		}, len(raw))
		for i, r := range raw {
			out[i].Name, out[i].Pin = r.Name, Pin{r.Lat, r.Lng}
		}
		return out
	}()
)

// pb builds protocol buffer bytes for hand-made tiles.
type pb []byte

func (b pb) varint(v uint64) pb {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}
func (b pb) key(num, wire int) pb       { return b.varint(uint64(num<<3 | wire)) }
func (b pb) bytes(num int, v []byte) pb { return append(b.key(num, 2).varint(uint64(len(v))), v...) }
func (b pb) uint(num int, v uint64) pb  { return b.key(num, 0).varint(v) }
func (b pb) packed(num int, vs ...uint32) pb {
	var p pb
	for _, v := range vs {
		p = p.varint(uint64(v))
	}
	return b.bytes(num, p)
}
func zz(v int32) uint32 { return uint32((v << 1) ^ (v >> 31)) }

// newFeature is a feature as a tile carries it: the properties and the
// geometry encoded into a layer and decoded again.
func newFeature(t testing.TB, kind geomType, geometry []uint32, props map[string]any) feature {
	t.Helper()
	keys := slices.Sorted(maps.Keys(props))
	layerBytes := pb{}.uint(15, 2).bytes(1, []byte("building")).uint(5, 4096)
	var tags []uint32
	for i, k := range keys {
		var v pb
		switch x := props[k].(type) {
		case string:
			v = v.bytes(1, []byte(x))
		case float64:
			v = append(v.key(3, 1), binary.LittleEndian.AppendUint64(nil, math.Float64bits(x))...)
		case int64:
			v = v.uint(6, uint64((x<<1)^(x>>63)))
		case bool:
			b := uint64(0)
			if x {
				b = 1
			}
			v = v.uint(7, b)
		default:
			t.Fatalf("property %s: %T", k, x)
		}
		layerBytes = layerBytes.bytes(3, []byte(k)).bytes(4, v)
		tags = append(tags, uint32(i), uint32(i))
	}
	layerBytes = layerBytes.bytes(2, pb{}.packed(2, tags...).uint(3, uint64(kind)).packed(4, geometry...))
	ls, err := decodeTile(pb{}.bytes(3, layerBytes), layers)
	if err != nil {
		t.Fatal(err)
	}
	return ls["building"].features[0]
}

// square is a polygon feature's geometry: one clockwise (on screen) ring.
func square(x, y, size int32) []uint32 {
	return []uint32{
		1 | 1<<3, zz(x), zz(y),
		2 | 3<<3, zz(size), 0, 0, zz(size), zz(-size), 0,
		7 | 1<<3,
	}
}

func TestDecodeTileReadsLayersPropertiesAndRings(t *testing.T) {
	feature := pb{}.packed(2, 0, 0, 1, 1).uint(3, 3).packed(4, square(100, 200, 50)...)
	layerBytes := pb{}.uint(15, 2).bytes(1, []byte("building")).bytes(2, feature).
		bytes(3, []byte("render_height")).bytes(3, []byte("hide_3d")).
		bytes(4, pb{}.uint(4, 12)).bytes(4, pb{}.uint(7, 1)).uint(5, 4096)
	other := pb{}.bytes(1, []byte("poi")).uint(5, 4096)
	tile := pb{}.bytes(3, layerBytes).bytes(3, other)

	ls, err := decodeTile(tile, layers)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ls["poi"]; ok {
		t.Fatal("a layer the picture does not read was decoded")
	}
	l := ls["building"]
	if l == nil || l.extent != 4096 || len(l.features) != 1 {
		t.Fatalf("building layer = %+v", l)
	}
	f := l.features[0]
	if f.kind != geomPolygon || f.num("render_height") != 12 || !f.flag("hide_3d") {
		t.Fatalf("feature = %+v", f)
	}
	paths := f.paths()
	want := []tpoint{{100, 200}, {150, 200}, {150, 250}, {100, 250}, {100, 200}}
	if len(paths) != 1 || len(paths[0]) != len(want) {
		t.Fatalf("paths = %v", paths)
	}
	for i, p := range want {
		if paths[0][i] != p {
			t.Fatalf("paths = %v, want %v", paths[0], want)
		}
	}
	if area(openRing(paths[0])) <= 0 {
		t.Fatal("an exterior ring must have a positive area in tile units")
	}
	if !f.boxed || f.lo != (tpoint{100, 200}) || f.hi != (tpoint{150, 250}) {
		t.Fatalf("box = %v %v %v", f.lo, f.hi, f.boxed)
	}
}

// paths decodes the geometry into its paths: a polygon's rings closed
// (first point repeated at the end), a line's parts open.
func (f feature) paths() [][]tpoint {
	var out [][]tpoint
	f.eachPath(nil, func(path []tpoint) { out = append(out, slices.Clone(path)) })
	return out
}

func TestDecodeTileRefusesTruncatedBytes(t *testing.T) {
	tile := pb{}.bytes(3, pb{}.bytes(1, []byte("building")))
	if _, err := decodeTile(tile[:len(tile)-3], layers); err == nil {
		t.Fatal("a truncated tile decoded")
	}
}

func TestDecodeFixtureTile(t *testing.T) {
	id := tilesAround(newFrame(places[2].Pin), 1)[0] // Varaždin's centre
	data, err := fixtures.Tile(t.Context(), Zoom, id.x, id.y)
	if err != nil || data == nil {
		t.Fatalf("fixture %v: %v", id, err)
	}
	ls, err := decodeTile(data, layers)
	if err != nil {
		t.Fatal(err)
	}
	b := ls["building"]
	if b == nil || b.extent != 4096 || len(b.features) == 0 {
		t.Fatalf("no buildings in Varaždin's tile: %+v", b)
	}
	if ls["transportation"] == nil {
		t.Fatal("no streets in Varaždin's tile")
	}
}

// TestAMissingTileIsNotExist: a tile a source does not hold is the file
// system's fs.ErrNotExist, and a pin with none of its tiles is ErrNoTiles.
func TestAMissingTileIsNotExist(t *testing.T) {
	data, err := fixtures.Tile(t.Context(), Zoom, 0, 0)
	if data != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing tile = %v, %v, want fs.ErrNotExist", data, err)
	}
	asked := 0
	none := tilesFunc(func(context.Context, int, int, int) ([]byte, error) {
		asked++
		return nil, fmt.Errorf("no such tile: %w", fs.ErrNotExist)
	})
	if _, err := Render(t.Context(), none, places[0].Pin); !errors.Is(err, ErrNoTiles) || asked == 0 {
		t.Errorf("a source without the pin's tiles: %v after %d tiles, want ErrNoTiles", err, asked)
	}
}

// TestATileOfNoBytesIsATile: bytes with no error are a tile, also when
// there are none of them (an archive entry of length zero), so the pin is
// covered and has too few buildings, not no tiles. Nil and empty are the
// same: a source cannot say "missing" by which of the two it returns.
func TestATileOfNoBytesIsATile(t *testing.T) {
	for name, data := range map[string][]byte{"nil": nil, "empty": {}} {
		blank := tilesFunc(func(context.Context, int, int, int) ([]byte, error) { return data, nil })
		if _, err := Render(t.Context(), blank, places[0].Pin); !errors.Is(err, ErrTooSparse) {
			t.Errorf("%s tiles with no error: %v, want ErrTooSparse", name, err)
		}
	}
}

// TestADrawingStopsWhenItsContextDoes: a context that is done reads
// nothing, one that ends while the tiles are read stops before the next
// tile, whether or not the source looks at it, and the error is the
// context's.
func TestADrawingStopsWhenItsContextDoes(t *testing.T) {
	pin := places[1].Pin // Zagreb: more than one tile
	if n := len(TilesFor(pin)); n < 2 {
		t.Fatalf("the place reads %d tiles: the test needs two", n)
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	asked := 0
	counting := tilesFunc(func(ctx context.Context, z, x, y int) ([]byte, error) {
		asked++
		return fixtures.Tile(context.Background(), z, x, y) // a source that ignores its context
	})
	if _, err := Render(done, counting, pin); !errors.Is(err, context.Canceled) || asked != 0 {
		t.Errorf("a context already done: %v after %d tiles, want context.Canceled and none", err, asked)
	}
	if _, err := fixtures.Tile(done, Zoom, 0, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("a tile read with a context already done: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	asked = 0
	stopping := tilesFunc(func(_ context.Context, z, x, y int) ([]byte, error) {
		asked++
		cancel() // the request went away while the first tile was read
		return fixtures.Tile(context.Background(), z, x, y)
	})
	pic, err := Render(ctx, stopping, pin)
	if !errors.Is(err, context.Canceled) || asked != 1 || pic.SVG != nil {
		t.Errorf("a context done after the first tile: %v after %d tiles with %d bytes, want context.Canceled, one and none", err, asked, len(pic.SVG))
	}

	// A deadline is the same, in its own word.
	late, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := Render(late, fixtures, pin); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a deadline already past: %v", err)
	}
}

func TestTileUnitsRoundTripToMetres(t *testing.T) {
	pin := Pin{45.0827, 13.6312}
	fr := newFrame(pin)
	ids := tilesAround(fr, 400)
	if len(ids) == 0 || len(ids) > 4 {
		t.Fatalf("tiles around Rovinj = %v", ids)
	}
	for _, id := range ids {
		ox, oy, u := fr.tile(id, 4096)
		for _, p := range []point{{0, 0}, {123.4, -56.7}, {-400, 400}} {
			back := fr.toLocal(ox, oy, u, fr.fromLocal(ox, oy, u, p))
			if math.Hypot(back.x-p.x, back.y-p.y) > 1e-6 {
				t.Fatalf("round trip of %v = %v", p, back)
			}
		}
	}
	// The pin is in exactly one of the tiles, at its local origin.
	in := 0
	for _, id := range ids {
		ox, oy, u := fr.tile(id, 4096)
		q := fr.fromLocal(ox, oy, u, point{})
		if q.x >= 0 && q.x < 4096 && q.y >= 0 && q.y < 4096 {
			in++
		}
	}
	if in != 1 {
		t.Fatalf("the pin is in %d tiles", in)
	}
	// One unit of a zoom-14 tile is about 0.42 m of ground at 45°.
	ox, oy, u := fr.tile(ids[0], 4096)
	a, b := fr.toLocal(ox, oy, u, tpoint{0, 0}), fr.toLocal(ox, oy, u, tpoint{1, 0})
	if d := b.x - a.x; d < 0.40 || d > 0.44 {
		t.Fatalf("a tile unit is %.3f m", d)
	}
}

func TestHeights(t *testing.T) {
	f := func(props map[string]any) feature { return newFeature(t, geomPolygon, nil, props) }
	cases := []struct {
		props     map[string]any
		footprint float64
		z0, z1    float64
		guessed   bool
	}{
		{map[string]any{"render_height": int64(24)}, 300, 0, 24, false},
		{map[string]any{"render_height": int64(5)}, 30, 0, 3.5, true},
		{map[string]any{"render_height": int64(5)}, 100, 0, 7, true},
		{map[string]any{"render_height": int64(5)}, 500, 0, 9.5, true},
		{map[string]any{}, 2000, 0, 11, true},
		{map[string]any{"render_height": int64(12), "render_min_height": int64(12)}, 50, 12, 13, false},
		// Heights that are none are not believed: the ground, or a guess.
		{map[string]any{"render_height": int64(24), "render_min_height": math.NaN()}, 300, 0, 24, false},
		{map[string]any{"render_height": int64(24), "render_min_height": math.Inf(-1)}, 300, 0, 24, false},
		{map[string]any{"render_height": int64(24), "render_min_height": math.Inf(1)}, 300, 0, 24, false},
		{map[string]any{"render_height": int64(24), "render_min_height": int64(-6)}, 300, 0, 24, false},
		{map[string]any{"render_height": math.NaN()}, 500, 0, 9.5, true},
		{map[string]any{"render_height": math.Inf(1)}, 500, 0, 9.5, true},
		{map[string]any{"render_height": int64(-12)}, 500, 0, 9.5, true},
		{map[string]any{"render_height": math.NaN(), "render_min_height": int64(20)}, 500, 20, 21, true},
	}
	for _, c := range cases {
		z0, z1, g := heights(f(c.props), c.footprint)
		if z0 != c.z0 || z1 != c.z1 || g != c.guessed {
			t.Errorf("heights(%v, %v) = %v %v %v, want %v %v %v", c.props, c.footprint, z0, z1, g, c.z0, c.z1, c.guessed)
		}
	}
}

// mustDraw draws a scene.
func mustDraw(t testing.TB, sc scene, radius float64) Picture {
	t.Helper()
	pic, err := draw(t.Context(), sc, radius)
	if err != nil {
		t.Fatal(err)
	}
	return pic
}

// box is a hand-made prism with its south-west corner at (x, y).
func box(name string, x, y, w, d, h float64) *prism {
	pts := []point{{x, y}, {x + w, y}, {x + w, y + d}, {x, y + d}}
	return &prism{outer: ring{pts: pts, cut: make([]bool, 4)}, z1: h, guessed: name != ""}
}

func indexOf(ps []*prism, p *prism) int {
	for i, q := range ps {
		if q == p {
			return i
		}
	}
	return -1
}

func TestOrderDrawsFarBeforeNear(t *testing.T) {
	foot := point{0, -520}
	near, mid, far := box("near", -5, 0, 10, 10, 20), box("mid", -5, 30, 10, 10, 20), box("far", -5, 60, 10, 10, 20)
	ps := []*prism{near, far, mid}
	if cycles, err := order(t.Context(), ps, foot); cycles != 0 || err != nil {
		t.Fatalf("cycles = %d", cycles)
	}
	if !(indexOf(ps, far) < indexOf(ps, mid) && indexOf(ps, mid) < indexOf(ps, near)) {
		t.Fatalf("order = far %d, mid %d, near %d", indexOf(ps, far), indexOf(ps, mid), indexOf(ps, near))
	}
}

func TestOrderPutsABoxInsideAnLInFrontOfItsBackWing(t *testing.T) {
	foot := point{0, -520}
	// An L whose long wing runs behind (north of) a tall box and whose
	// short wing stands west of it, and a low box in front of both.
	l := &prism{outer: ring{pts: []point{{-40, 0}, {-30, 0}, {-30, 40}, {40, 40}, {40, 60}, {-40, 60}}, cut: make([]bool, 6)}, z1: 15}
	inner := box("inner", -10, 10, 15, 15, 30)
	front := box("front", -10, -30, 15, 10, 5)
	ps := []*prism{front, inner, l}
	if cycles, err := order(t.Context(), ps, foot); cycles != 0 || err != nil {
		t.Fatalf("cycles = %d", cycles)
	}
	if indexOf(ps, l) > indexOf(ps, inner) || indexOf(ps, inner) > indexOf(ps, front) {
		t.Fatalf("back wing %d, inner %d, front %d", indexOf(ps, l), indexOf(ps, inner), indexOf(ps, front))
	}
}

func TestOrderDrawsAPavilionInACourtyardAfterTheFarWing(t *testing.T) {
	foot := point{0, -520}
	// A ring-shaped block, its courtyard a hole, with a pavilion in the
	// courtyard: the pavilion stands in front of the far wing.
	block := &prism{
		outer: ring{pts: []point{{-50, 0}, {50, 0}, {50, 100}, {-50, 100}}, cut: make([]bool, 4)},
		holes: []ring{{pts: []point{{-30, 20}, {-30, 80}, {30, 80}, {30, 20}}, cut: make([]bool, 4)}},
		z1:    12,
	}
	far := box("far", -20, 140, 40, 20, 12)
	pavilion := box("pavilion", -5, 40, 10, 10, 6)
	ps := []*prism{pavilion, block, far}
	if _, err := order(t.Context(), ps, foot); err != nil {
		t.Fatal(err)
	}
	if indexOf(ps, far) > indexOf(ps, block) {
		t.Fatalf("far %d drawn after block %d", indexOf(ps, far), indexOf(ps, block))
	}
}

func TestClipRectMarksTheTileEdgeAsCut(t *testing.T) {
	// A square straddling the tile's east edge.
	pts, cut := clipRect([]tpoint{{4000, 100}, {4200, 100}, {4200, 300}, {4000, 300}}, 4096)
	if len(pts) != 4 {
		t.Fatalf("clipped = %v", pts)
	}
	cuts := 0
	for i, c := range cut {
		if c {
			cuts++
			a, b := pts[i], pts[(i+1)%len(pts)]
			if a.x != 4096 || b.x != 4096 {
				t.Fatalf("cut edge %v-%v is not on the tile edge", a, b)
			}
		}
	}
	if cuts != 1 {
		t.Fatalf("cut edges = %d, want 1", cuts)
	}
	if pts2, _ := clipRect([]tpoint{{5000, 100}, {5100, 100}, {5100, 200}}, 4096); pts2 != nil {
		t.Fatalf("a ring outside the tile survived: %v", pts2)
	}

	// An L whose one wing crosses the east side and whose other ends on
	// the south side: the edge the clip makes on the east side is cut,
	// the L's own wall on the south side is a wall. Every edge on a side
	// was cut, so that wall was drawn in neither tile.
	pts, cut = clipRect([]tpoint{{4000, 3000}, {4200, 3000}, {4200, 3100}, {4050, 3100}, {4050, 4096}, {4000, 4096}}, 4096)
	for i, c := range cut {
		a, b := pts[i], pts[(i+1)%len(pts)]
		if east := a.x == 4096 && b.x == 4096; c != east {
			t.Errorf("edge %v-%v: cut %v, want %v", a, b, c, east)
		}
	}
	if len(cut) != 6 {
		t.Errorf("the L clips to %v", pts)
	}
}

// TestAClippedLineComesBackInItsPieces: a line that leaves the window and
// comes back is two pieces, cut where it crosses, and what runs on inside
// stays one.
func TestAClippedLineComesBackInItsPieces(t *testing.T) {
	// Along y=50: in, out past the east side, back in, and on inside.
	line := []tpoint{{10, 50}, {90, 50}, {150, 50}, {150, 60}, {90, 60}, {10, 60}}
	got := clipLineRect(line, 100)
	want := [][]tpoint{{{10, 50}, {90, 50}, {100, 50}}, {{100, 60}, {90, 60}, {10, 60}}}
	if len(got) != len(want) || !slices.Equal(got[0], want[0]) || !slices.Equal(got[1], want[1]) {
		t.Errorf("clipLineRect = %v, want %v", got, want)
	}
	if got := clipLineRect([]tpoint{{150, 10}, {150, 90}}, 100); got != nil {
		t.Errorf("a line outside the square left %v", got)
	}

	// The same across a circle of 100 m: the chord's ends are on it.
	street := []point{{-50, 0}, {50, 0}, {150, 0}, {150, 60}, {50, 60}, {-50, 60}}
	parts := clipLineCircle(street, 100)
	if len(parts) != 2 || len(parts[0]) != 3 || len(parts[1]) != 3 {
		t.Fatalf("clipLineCircle = %v, want two pieces of three points", parts)
	}
	if end, start := parts[0][2], parts[1][0]; math.Abs(end.x-100) > 1e-9 || end.y != 0 || math.Abs(start.x-80) > 1e-9 || start.y != 60 {
		t.Errorf("the pieces end at %v and start again at %v, want (100, 0) and (80, 60)", end, start)
	}
	// A point repeated along the line breaks nothing.
	if got := clipLineCircle([]point{{-10, 0}, {-10, 0}, {10, 0}}, 100); len(got) != 1 || len(got[0]) != 2 {
		t.Errorf("a line with a repeated point = %v", got)
	}
}

// TestALineThatLeavesAndReentersCostsWhatItKeeps: a line that crosses
// the window's edge again and again comes back in as many pieces, each
// kept at its own length. Each piece was sized for the rest of the line,
// so a road of 16,000 points zigzagging over a tile's side allocated a
// gigabyte (N²/4 points), and so did one over the disc's circle.
func TestALineThatLeavesAndReentersCostsWhatItKeeps(t *testing.T) {
	const n = 16000
	over, across := make([]tpoint, n), make([]point, n)
	for i := range n {
		over[i], across[i] = tpoint{-10, 100}, point{195, 0}
		if i%2 == 1 {
			over[i], across[i] = tpoint{10, 100}, point{205, 0}
		}
	}
	var rect [][]tpoint
	if mb := allocatedMB(func() { rect = clipLineRect(over, 4096) }); mb > 8 {
		t.Errorf("clipping a line of %d points over the square's side allocated %.0f MB", n, mb)
	}
	var circle [][]point
	if mb := allocatedMB(func() { circle = clipLineCircle(across, 200) }); mb > 8 {
		t.Errorf("clipping a line of %d points across the circle allocated %.0f MB", n, mb)
	}
	if len(rect) != n/2 || len(circle) != n/2 {
		t.Fatalf("%d and %d pieces, want %d each", len(rect), len(circle), n/2)
	}
	for _, p := range circle {
		if len(p) > 3 || cap(p) > 4 {
			t.Fatalf("a piece of %d points kept with room for %d", len(p), cap(p))
		}
	}

	// The whole drawing: one such road in a tile of a hundred and some
	// bytes, by the pin near the tile's west side.
	geometry := []uint32{1 | 1<<3, zz(-10), zz(100), 2 | uint32(n-1)<<3}
	for i := 1; i < n; i++ {
		geometry = append(geometry, zz(20*int32(1-2*((i+1)%2))), 0)
	}
	tile := gzipTile(pb{}.uint(15, 2).bytes(1, []byte("transportation")).uint(5, 4096).
		bytes(3, []byte("class")).bytes(4, pb{}.bytes(1, []byte("minor"))).
		bytes(2, pb{}.packed(2, 0, 0).uint(3, uint64(geomLine)).packed(4, geometry...)))
	src := tilesFunc(func(_ context.Context, z, x, y int) ([]byte, error) {
		if x == 8900 && y == 5900 {
			return tile, nil
		}
		return nil, fs.ErrNotExist
	})
	var err error
	mb := allocatedMB(func() {
		_, err = RenderWith(t.Context(), src, pinAt(8900, 5900, 500, 100), Options{DrawSparse: true})
	})
	if err != nil {
		t.Fatal(err)
	}
	if mb > 64 {
		t.Errorf("drawing a road of %d points in a tile of %d bytes allocated %.0f MB", n, len(tile), mb)
	}
}

// allocatedMB is how many megabytes f allocates.
func allocatedMB(f func()) float64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / 1e6
}

// gzipTile is a tile of one layer, gzipped as the archives store tiles.
func gzipTile(layer pb) []byte {
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	_, _ = zw.Write(pb{}.bytes(3, layer))
	_ = zw.Close()
	return packed.Bytes()
}

// pinAt is the pin at (ux, uy) in the units of tile (x, y) at Zoom.
func pinAt(x, y int, ux, uy float64) Pin {
	n := float64(int(1) << Zoom)
	wx, wy := (float64(x)+ux/4096)/n, (float64(y)+uy/4096)/n
	return Pin{Lat: math.Atan(math.Sinh(math.Pi*(1-2*wy))) * 180 / math.Pi, Lng: wx*360 - 180}
}

// TestARingInsideItsTileIsWhatClippingWouldLeave: clipRect does not clip
// a ring that stands inside the tile's square, and gives exactly what
// clipping it gave, for every ring of every fixture tile. A ring that
// reaches a side without going past it keeps the points clipping leaves,
// and its edge along the side is a wall the building has there, not a
// cut: the footprint does not go on into the next tile.
func TestARingInsideItsTileIsWhatClippingWouldLeave(t *testing.T) {
	inside, onSide, reaching := 0, 0, 0
	strictly := func(r []tpoint, size float64) bool {
		for _, p := range r {
			if !(p.x > 0 && p.x < size && p.y > 0 && p.y < size) {
				return false
			}
		}
		return true
	}
	seen := map[[3]int]bool{}
	for _, p := range places {
		for _, id := range TilesFor(p.Pin) {
			if seen[id] {
				continue
			}
			seen[id] = true
			data, err := fixtures.Tile(t.Context(), id[0], id[1], id[2])
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			ls, err := decodeTile(data, layers)
			if err != nil {
				t.Fatal(err)
			}
			for name, l := range ls {
				for _, f := range l.features {
					if f.kind != geomPolygon {
						continue
					}
					for _, path := range f.paths() {
						r := openRing(path)
						got, gotCut := clipRect(r, l.extent)
						want, wantCut := clipSides(r, l.extent)
						switch {
						case strictly(r, l.extent):
							inside++
							if !slices.Equal(got, want) || !slices.Equal(gotCut, wantCut) {
								t.Fatalf("tile %v, layer %s: clipRect gives %v %v, clipping %v %v", id, name, got, gotCut, want, wantCut)
							}
						case insideSquare(r, l.extent):
							onSide++
							if !slices.Equal(got, want) || slices.Contains(gotCut, true) {
								t.Fatalf("tile %v, layer %s: a ring on the side gives %v %v, clipping %v", id, name, got, gotCut, want)
							}
						default:
							reaching++
							if !slices.Equal(got, want) || !slices.Equal(gotCut, wantCut) {
								t.Fatalf("tile %v, layer %s: clipRect gives %v %v, clipping %v %v", id, name, got, gotCut, want, wantCut)
							}
						}
					}
				}
			}
		}
	}
	if inside == 0 || onSide == 0 || reaching == 0 {
		t.Fatalf("%d rings inside their tile, %d on its side and %d past it: the test compares too little", inside, onSide, reaching)
	}
	t.Logf("%d rings inside their tile, %d on its side, %d past it", inside, onSide, reaching)

	// On a side is a wall: nothing is cut.
	if _, cut := clipRect([]tpoint{{0, 100}, {50, 100}, {50, 200}, {0, 200}}, 4096); slices.Contains(cut, true) {
		t.Error("a ring with an edge on the tile's side has a cut edge")
	}
	// Past a side, the edge along it is a cut.
	if _, cut := clipRect([]tpoint{{-10, 100}, {50, 100}, {50, 200}, {-10, 200}}, 4096); !slices.Contains(cut, true) {
		t.Error("a ring cut by the tile's side has no cut edge")
	}
	// The neighbour's copy of a footprint on the side, in its buffer,
	// clips to nothing, its points along the side included.
	if pts, _ := clipRect([]tpoint{{-50, 100}, {0, 100}, {0, 150}, {0, 200}, {-50, 200}}, 4096); pts != nil {
		t.Errorf("the neighbour's copy of a footprint on the side leaves %v", pts)
	}
	// Repeated points go, as clipping drops them.
	if pts, _ := clipRect([]tpoint{{10, 10}, {10, 10}, {20, 10}, {20, 20}, {10, 10}}, 4096); len(pts) != 3 {
		t.Errorf("a ring with repeated points keeps %v", pts)
	}
	if pts, _ := clipRect([]tpoint{{10, 10}, {20, 10}}, 4096); pts != nil {
		t.Errorf("two points make a ring: %v", pts)
	}
}

func TestACutEdgeDrawsNoWallAndNoOutline(t *testing.T) {
	cam := newCamera(360, 0)
	// The west half of a building cut along x = 0 by a tile edge: the cut
	// edge (east, from (0,0) to (0,10)) faces the camera's foot at
	// (0, -520) only obliquely, so make it the south edge instead.
	whole := box("", -10, 0, 20, 10, 10)
	half := box("", -10, 0, 20, 10, 10)
	half.outer.cut[0] = true // the south edge, which faces the camera
	draw := func(p *prism) string {
		w := newSVGWriter(t.Context(), cam)
		w.prism(p, cam.foot())
		return w.buf.String()
	}
	a, b := draw(whole), draw(half)
	if strings.Count(b, "Z") >= strings.Count(a, "Z") {
		t.Fatalf("the cut wall was drawn:\n%s\n%s", a, b)
	}
	if !strings.Contains(b, `fill="none"`) {
		t.Fatalf("a cut roof must be outlined apart from its fill:\n%s", b)
	}
	// The roof outline has the three edges the building has, not the cut.
	outline := b[strings.LastIndex(b, `fill="none"`):]
	if n := strings.Count(outline, "M"); n != 3 {
		t.Fatalf("roof outline has %d edges, want 3:\n%s", n, outline)
	}
}

func TestEveryPlaceRendersInOrder(t *testing.T) {
	// The fixture counts move when the fixtures are refreshed (README).
	// A tile edge crosses three of the discs (Zagreb, Zelena Laguna and
	// Delnice), where a footprint cut in two counts once.
	want := map[string]struct {
		buildings int
		pinned    bool
		sparse    bool
	}{
		"split-riva":         {135, true, false},
		"zagreb-vukovarska":  {47, false, false},
		"varazdin-centre":    {80, false, false},
		"porec-riva":         {141, false, false},
		"komiza-harbour":     {321, false, false},
		"rovinj-old-town":    {452, false, false},
		"makarska-riva":      {123, false, false},
		"zelena-laguna-camp": {96, false, false},
		"sv-martin-na-muri":  {165, false, false},
		"delnice-centre":     {126, false, false},
		"zagreb-jankomir":    {22, false, true},
	}
	for _, p := range places {
		// Drawn whatever its density, so the sparse place is counted too.
		pic, err := RenderWith(t.Context(), fixtures, p.Pin, Options{DrawSparse: true})
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		sparse := pic.Buildings < MinBuildings
		w := want[p.Name]
		t.Logf("%-20s radius %3.0f buildings %4d guessed %4d faces %5d cycles %d svg %d KB pinned %v", p.Name, pic.Radius, pic.Buildings, pic.Guessed, pic.Faces, pic.Cycles, len(pic.SVG)/1024, pic.Pinned)
		if pic.Buildings != w.buildings {
			t.Errorf("%s: buildings = %d, want %d", p.Name, pic.Buildings, w.buildings)
		}
		if pic.Pinned != w.pinned {
			t.Errorf("%s: pinned = %v, want %v", p.Name, pic.Pinned, w.pinned)
		}
		if sparse != w.sparse {
			t.Errorf("%s: sparse = %v, want %v", p.Name, sparse, w.sparse)
		}
		if pic.Cycles != 0 {
			t.Errorf("%s: %d order cycles", p.Name, pic.Cycles)
		}
		if !bytes.HasPrefix(pic.SVG, []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1600 1000"><g id="s"`)) {
			t.Errorf("%s: svg starts %q", p.Name, pic.SVG[:80])
		}
	}
}

// updateGolden rewrites testdata/pictures.sha256 from what the fixtures
// draw: go test -run TestTheFixturesDrawTheSameBytesEverywhere -update.
var updateGolden = flag.Bool("update", false, "rewrite testdata/pictures.sha256")

// TestTheFixturesDrawTheSameBytesEverywhere: every fixture picture, at
// its own radius, at 360 m and at WidestRadius, is the bytes whose SHA-256
// testdata/pictures.sha256 holds, on every architecture. The same tiles
// drew other bytes on arm64 than on amd64 (four of 44 fixture pictures,
// points kept or dropped by the disc's clip) while Go fused multiplies
// and adds on the one and not the other and package math's functions
// differed in their last bits. A change to what the fixtures draw changes
// this file, and bumps StyleVersion.
func TestTheFixturesDrawTheSameBytesEverywhere(t *testing.T) {
	const golden = "testdata/pictures.sha256"
	var got strings.Builder
	for _, p := range places {
		for _, r := range []float64{0, 360, WidestRadius} {
			pic, err := RenderWith(t.Context(), fixtures, p.Pin, Options{Radius: r, DrawSparse: true})
			if err != nil {
				t.Fatalf("%s at %v m: %v", p.Name, r, err)
			}
			fmt.Fprintf(&got, "%x  %s %v\n", sha256.Sum256(pic.SVG), p.Name, r)
		}
	}
	if *updateGolden {
		if err := os.WriteFile(golden, []byte(got.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	wantLines, gotLines := strings.Split(string(want), "\n"), strings.Split(got.String(), "\n")
	if len(wantLines) != len(gotLines) {
		t.Fatalf("%d pictures, %s holds %d", len(gotLines)-1, golden, len(wantLines)-1)
	}
	for i := range gotLines {
		if gotLines[i] != wantLines[i] {
			t.Errorf("drew %q, %s holds %q (on %s/%s)", gotLines[i], golden, wantLines[i], runtime.GOOS, runtime.GOARCH)
		}
	}
}

func TestTheSameInputDrawsTheSameBytes(t *testing.T) {
	pin := places[0].Pin
	a, err := Render(t.Context(), fixtures, pin)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Render(t.Context(), fixtures, pin)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.SVG, b.SVG) {
		t.Fatal("two renders of one pin differ")
	}
}

// TestASparsePlaceHasNoPictureUnlessAskedFor: an error comes with no
// picture, so a caller that forgets to look at the error shows nothing
// rather than a few sheds; a tool that wants to see them says so.
func TestASparsePlaceHasNoPictureUnlessAskedFor(t *testing.T) {
	jankomir := places[len(places)-1].Pin
	pic, err := Render(t.Context(), fixtures, jankomir)
	if !errors.Is(err, ErrTooSparse) {
		t.Fatalf("Jankomir: %v, want ErrTooSparse", err)
	}
	if pic.SVG != nil || pic.Buildings != 0 || pic.Radius != 0 || pic.Faces != 0 {
		t.Fatalf("a picture came with the error: %d bytes, %+v", len(pic.SVG), pic)
	}
	drawn, err := RenderWith(t.Context(), fixtures, jankomir, Options{DrawSparse: true})
	if err != nil || len(drawn.SVG) == 0 || drawn.Buildings == 0 || drawn.Buildings >= MinBuildings {
		t.Fatalf("asked for: %d bytes, %d buildings, %v", len(drawn.SVG), drawn.Buildings, err)
	}
	// It changes nothing for a place that has its picture.
	split := places[0].Pin
	a, errA := Render(t.Context(), fixtures, split)
	b, errB := RenderWith(t.Context(), fixtures, split, Options{DrawSparse: true})
	if errA != nil || errB != nil || !bytes.Equal(a.SVG, b.SVG) {
		t.Fatalf("Split with and without DrawSparse: %v, %v, the same bytes %v", errA, errB, bytes.Equal(a.SVG, b.SVG))
	}
}

func TestAPinOutsideTheTilesHasNoPicture(t *testing.T) {
	if _, err := Render(t.Context(), fixtures, Pin{48.2082, 16.3738}); !errors.Is(err, ErrNoTiles) {
		t.Fatalf("Vienna: %v", err)
	}
}

func TestTownsAreDrawnCloserThanVillages(t *testing.T) {
	radius := map[string]float64{}
	for _, p := range places {
		pic, err := RenderWith(t.Context(), fixtures, p.Pin, Options{DrawSparse: true})
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		if pic.Radius < MinRadius || pic.Radius > MaxRadius {
			t.Fatalf("%s: radius %.0f outside the bounds", p.Name, pic.Radius)
		}
		radius[p.Name] = pic.Radius
	}
	// Zagreb's large blocks are few: counting buildings would draw it
	// about 280 m around, their area draws it as close as the old towns.
	towns := []string{"split-riva", "zagreb-vukovarska", "varazdin-centre", "porec-riva", "rovinj-old-town", "makarska-riva"}
	villages := []string{"zelena-laguna-camp", "sv-martin-na-muri", "delnice-centre"}
	for _, town := range towns {
		if radius[town] > 220 {
			t.Errorf("%s is drawn %.0f m around", town, radius[town])
		}
		for _, village := range villages {
			if radius[town] >= radius[village] {
				t.Errorf("%s (%.0f m) is not drawn closer than %s (%.0f m)", town, radius[town], village, radius[village])
			}
		}
	}

	fixed, err := RenderWith(t.Context(), fixtures, places[0].Pin, Options{Radius: 360})
	if err != nil || fixed.Radius != 360 {
		t.Fatalf("a fixed radius: %.0f, %v", fixed.Radius, err)
	}
}

func TestThePinIsWhereTheCameraAims(t *testing.T) {
	for _, radius := range []float64{MinRadius, MaxRadius} {
		for _, target := range []float64{0, 12, 40} {
			c := newCamera(radius, target)
			p := c.project(0, 0, target)
			if math.Abs(p.x-Width*PinX) > 1e-9 || math.Abs(p.y-Height*PinY) > 1e-9 {
				t.Fatalf("radius %v, target %v projects to %v", radius, target, p)
			}
		}
	}
}

// tilesFunc is a tile source in a function.
type tilesFunc func(ctx context.Context, z, x, y int) ([]byte, error)

func (f tilesFunc) Tile(ctx context.Context, z, x, y int) ([]byte, error) { return f(ctx, z, x, y) }

// TestAPinOffTheMapHasNoPictureAndReadsNoTiles: towards a pole a metre
// spans ever more of the world, and the tiles around a pin there were
// listed without end (7 GB of them at 89.999°) before one was read.
func TestAPinOffTheMapHasNoPictureAndReadsNoTiles(t *testing.T) {
	read := 0
	counting := tilesFunc(func(context.Context, int, int, int) ([]byte, error) { read++; return nil, fs.ErrNotExist })
	for _, pin := range []Pin{
		{89.999, 16}, {90, 16}, {-90, 16}, {85.06, 16}, {45, 181}, {45, -181},
		{math.NaN(), 16}, {45, math.NaN()}, {math.Inf(1), 16}, {45, math.Inf(-1)},
	} {
		if pin.OnMap() {
			t.Errorf("%v: OnMap() = true", pin)
		}
		if _, err := Render(t.Context(), counting, pin); !errors.Is(err, ErrNoTiles) {
			t.Errorf("%v: %v, want ErrNoTiles", pin, err)
		}
		if got := TilesFor(pin); got != nil {
			t.Errorf("%v: %d tiles listed", pin, len(got))
		}
	}
	if read != 0 {
		t.Errorf("%d tiles were asked for", read)
	}
	// The edges themselves are on the map.
	for _, pin := range []Pin{{MaxLatitude, 16}, {-MaxLatitude, 16}, {45, 180}, {45, -180}, {0, 0}} {
		if !pin.OnMap() {
			t.Errorf("%v: OnMap() = false", pin)
		}
	}
	// The northernmost pin on the map is the widest case: a few tiles.
	if n := len(TilesFor(Pin{MaxLatitude, 16})); n == 0 || n > 36 {
		t.Errorf("a pin at Web Mercator's edge lists %d tiles", n)
	}
	if _, err := Render(t.Context(), counting, Pin{MaxLatitude, 16}); !errors.Is(err, ErrNoTiles) || read == 0 {
		t.Errorf("a pin at Web Mercator's edge: %v after %d tiles", err, read)
	}
}

// TestTilesAcrossTheAntimeridianAreRead: a pin by the antimeridian reads
// the tiles across it from the other end of the numbering and places them
// beside the pin, one world over. They were asked for as x = -1 or 2^Zoom,
// which no source holds, and the half of the disc across was empty.
func TestTilesAcrossTheAntimeridianAreRead(t *testing.T) {
	const last = 1<<Zoom - 1
	building := func(x, y int32) []byte {
		return gzipTile(pb{}.uint(15, 2).bytes(1, []byte("building")).uint(5, 4096).
			bytes(2, pb{}.uint(3, uint64(geomPolygon)).packed(4, square(x, y, 20)...)))
	}
	east, west := building(3700, 2000), building(50, 2000) // of tile last, and of tile 0
	var asked [][2]int
	src := tilesFunc(func(_ context.Context, z, x, y int) ([]byte, error) {
		asked = append(asked, [2]int{x, y})
		switch {
		case x == last && y == 8191:
			return east, nil
		case x == 0 && y == 8191:
			return west, nil
		}
		return nil, fs.ErrNotExist
	})
	for _, c := range []struct {
		name string
		pin  Pin
	}{
		{"west of the antimeridian", pinAt(last, 8191, 4002, 2010)},
		{"east of it", pinAt(0, 8191, 40, 2010)},
	} {
		asked = nil
		sc, _, err := loadScene(t.Context(), src, c.pin, MaxRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range asked {
			if a[0] < 0 || a[0] > last {
				t.Errorf("%s: asked for tile x = %d", c.name, a[0])
			}
		}
		if len(sc.prisms) != 2 {
			t.Fatalf("%s: %d footprints, want the one on each side", c.name, len(sc.prisms))
		}
		// Tile 0's building is east of tile last's, 446 tile units (266 m) on.
		var xs []float64
		for _, p := range sc.prisms {
			xs = append(xs, centroid(p.outer.pts).x)
		}
		slices.Sort(xs)
		if d := xs[1] - xs[0]; math.Abs(d-266.3) > 0.5 {
			t.Errorf("%s: the footprints are %.1f m apart, want 266 m", c.name, d)
		}
		for _, x := range xs {
			if math.Abs(x) > MaxRadius+reachMargin {
				t.Errorf("%s: a footprint %.0f m east of the pin", c.name, x)
			}
		}
	}
	for _, lng := range []float64{-180, -179.9995, 179.9995, 180} {
		for _, id := range TilesFor(Pin{0.001, lng}) {
			if id[1] < 0 || id[1] > last {
				t.Errorf("TilesFor(%v) lists x = %d", lng, id[1])
			}
		}
	}
}

// TestARadiusTooWideIsRefused: a drawing's cost grows with its disc, so a
// radius over WidestRadius is refused before a tile is read; the widest
// one let through is drawn, from a list of tiles within the budget
// wherever the pin is.
func TestARadiusTooWideIsRefused(t *testing.T) {
	pin := places[0].Pin
	read := 0
	counting := tilesFunc(func(ctx context.Context, z, x, y int) ([]byte, error) {
		read++
		return fixtures.Tile(ctx, z, x, y)
	})
	for _, radius := range []float64{WidestRadius + 1, 3000, 1e6, 1e12, math.Inf(1)} {
		if _, err := RenderWith(t.Context(), counting, pin, Options{Radius: radius}); !errors.Is(err, ErrTooWide) {
			t.Errorf("radius %v: %v, want ErrTooWide", radius, err)
		}
	}
	if read != 0 {
		t.Errorf("%d tiles were read for radii that are refused", read)
	}
	widest, err := RenderWith(t.Context(), counting, pin, Options{Radius: WidestRadius})
	if err != nil || widest.Radius != WidestRadius || read == 0 {
		t.Errorf("the widest radius: drawn %v m around after %d tiles (%v)", widest.Radius, read, err)
	}
	for _, at := range []Pin{pin, {MaxLatitude, 16}, {-MaxLatitude, 16}, {0, 0}} {
		if n := len(tilesAround(newFrame(at), WidestRadius+reachMargin)); n == 0 || n > 144 {
			t.Errorf("%v: the widest radius lists %d tiles, want some and at most 144", at, n)
		}
	}
	if ids := tilesAround(newFrame(pin), 1e9); ids != nil {
		t.Errorf("%d tiles listed for a reach of a million kilometres", len(ids))
	}
	// A radius that is no number at all is the place's own.
	own, err := Render(t.Context(), fixtures, pin)
	if err != nil {
		t.Fatal(err)
	}
	for _, radius := range []float64{math.NaN(), -5} {
		pic, err := RenderWith(t.Context(), fixtures, pin, Options{Radius: radius})
		if err != nil || pic.Radius != own.Radius {
			t.Errorf("radius %v: drawn %v m around (%v), want the place's %v", radius, pic.Radius, err, own.Radius)
		}
	}
}

// TestARadiusTooNarrowIsRefused: a radius towards zero overflowed the
// camera's focal length, and 5e-324 drew NaN and Inf into the paths. A
// radius under NarrowestRadius is refused before a tile is read.
func TestARadiusTooNarrowIsRefused(t *testing.T) {
	pin := places[0].Pin
	read := 0
	counting := tilesFunc(func(ctx context.Context, z, x, y int) ([]byte, error) {
		read++
		return fixtures.Tile(ctx, z, x, y)
	})
	for _, radius := range []float64{5e-324, 1e-300, 1, NarrowestRadius - 0.1} {
		if _, err := RenderWith(t.Context(), counting, pin, Options{Radius: radius, DrawSparse: true}); !errors.Is(err, ErrTooNarrow) {
			t.Errorf("radius %v: %v, want ErrTooNarrow", radius, err)
		}
	}
	if read != 0 {
		t.Errorf("%d tiles were read for radii that are refused", read)
	}
	pic, err := RenderWith(t.Context(), counting, pin, Options{Radius: NarrowestRadius, DrawSparse: true})
	if err != nil || pic.Radius != NarrowestRadius || bytes.Contains(pic.SVG, []byte("NaN")) || bytes.Contains(pic.SVG, []byte("Inf")) {
		t.Errorf("the narrowest radius: drawn %v m around (%v)", pic.Radius, err)
	}
}

// edgeScene is three buildings on the edge between two tiles, each cut in
// two by it, as the two tiles carry them (each into its buffer), and a
// pin in the first one's western half: the shop; a penthouse standing on
// the shop from 12 m up; and a neighbour as high as the shop, south of it
// behind a party wall that ends on the tile edge.
func edgeScene(t *testing.T) scene {
	t.Helper()
	const extent = 4096
	n := float64(int(1) << Zoom)
	west, east := tileID{8900, 5900}, tileID{8901, 5900}
	// The pin: 5 units west of the shared edge, in the middle of the shop.
	wx := (float64(west.x) + float64(extent-5)/extent) / n
	wy := (float64(west.y) + 2000.0/extent) / n
	fr := newFrame(Pin{Lat: math.Atan(math.Sinh(math.Pi*(1-2*wy))) * 180 / math.Pi, Lng: wx*360 - 180})

	building := func(height, minHeight int64, geometry []uint32) feature {
		return newFeature(t, geomPolygon, geometry, map[string]any{"render_height": height, "render_min_height": minHeight})
	}
	// x is where the tile has its own east (or west) edge: the buildings
	// reach 20 units to either side of it.
	tile := func(x int32) map[string]*layer {
		return map[string]*layer{"building": {extent: extent, features: []feature{
			building(12, 0, square(x-20, 1980, 40)),  // the shop
			building(20, 12, square(x-10, 1990, 20)), // the penthouse
			building(12, 0, square(x-20, 2020, 40)),  // the neighbour
		}}}
	}
	var sc scene
	if err := sc.add(fr, west, tile(extent), 460); err != nil {
		t.Fatal(err)
	}
	if err := sc.add(fr, east, tile(0), 460); err != nil {
		t.Fatal(err)
	}
	if _, err := joinParts(t.Context(), sc.prisms, fr); err != nil {
		t.Fatal(err)
	}
	evenHeights(sc.prisms)
	if len(sc.prisms) != 6 {
		t.Fatalf("%d prisms, want each building's two halves", len(sc.prisms))
	}
	return sc
}

// rect is a polygon feature's geometry like square's, w by h.
func rect(x, y, w, h int32) []uint32 {
	return []uint32{
		1 | 1<<3, zz(x), zz(y),
		2 | 3<<3, zz(w), 0, 0, zz(h), zz(-w), 0,
		7 | 1<<3,
	}
}

// TestTheSidesOfACutBuildingAreOneHeight: a hall without a height in the
// map runs 300 tile units into the west tile and 40 into the east one.
// Each tile carries its own side and 64 units of the other (its buffer)
// and guesses a height from that: 11 m west of the edge, 9.5 m east of
// it, a step in the roof with no wall under it. The hall is one height,
// guessed from its whole footprint.
func TestTheSidesOfACutBuildingAreOneHeight(t *testing.T) {
	const extent, buffer = 4096, 64
	n := float64(int(1) << Zoom)
	west, east := tileID{8900, 5900}, tileID{8901, 5900}
	wx := (float64(west.x) + float64(extent-5)/extent) / n
	wy := (float64(west.y) + 2000.0/extent) / n
	fr := newFrame(Pin{Lat: math.Atan(math.Sinh(math.Pi*(1-2*wy))) * 180 / math.Pi, Lng: wx*360 - 180})
	hall := func(geometry []uint32) map[string]*layer {
		return map[string]*layer{"building": {extent: extent, features: []feature{
			newFeature(t, geomPolygon, geometry, map[string]any{"render_height": int64(schemaDefaultHeight)}),
		}}}
	}
	var sc scene
	// The west tile has all of the hall: its 40 units east are in the buffer.
	if err := sc.add(fr, west, hall(rect(extent-300, 1985, 340, 30)), 460); err != nil {
		t.Fatal(err)
	}
	// The east tile has those 40 units and 64 of the 300 west of its edge.
	if err := sc.add(fr, east, hall(rect(-buffer, 1985, buffer+40, 30)), 460); err != nil {
		t.Fatal(err)
	}
	if len(sc.prisms) != 2 {
		t.Fatalf("%d prisms, want the hall's two sides", len(sc.prisms))
	}
	w, e := sc.prisms[0], sc.prisms[1]
	if w.z1 != 11 || e.z1 != 9.5 || !w.guessed || !e.guessed {
		t.Fatalf("the tiles guess %v and %v m, want 11 and 9.5: the test shows nothing", w.z1, e.z1)
	}
	if _, err := joinParts(t.Context(), sc.prisms, fr); err != nil {
		t.Fatal(err)
	}
	evenHeights(sc.prisms)
	if w.whole() != e.whole() {
		t.Fatal("the two sides are not one building")
	}
	if w.z1 != 11 || e.z1 != 11 {
		t.Errorf("the sides stand %v and %v m, want both at 11, the guess for the whole hall", w.z1, e.z1)
	}

	// A height the map states is left alone, part by part.
	for _, p := range edgeScene(t).prisms {
		if want := map[float64]float64{0: 12, 12: 20}[p.z0]; p.z1 != want || p.guessed {
			t.Errorf("a part from %v m up stands %v m (guessed %v), want %v as the map says", p.z0, p.z1, p.guessed, want)
		}
	}

	// And in every fixture place: no building in parts of two heights.
	inParts := 0
	for _, p := range places {
		sc, _, err := loadScene(t.Context(), fixtures, p.Pin, MaxRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		tops := map[*prism]float64{}
		for _, pr := range sc.prisms {
			if !pr.guessed || (pr.of == nil && !pr.outer.hasCut()) {
				continue
			}
			b := pr.whole()
			if top, seen := tops[b]; seen && top != pr.z1 {
				t.Errorf("%s: a building's parts stand %v and %v m", p.Name, top, pr.z1)
			}
			tops[b] = pr.z1
			if pr.of != nil {
				inParts++
			}
		}
	}
	if inParts == 0 {
		t.Error("no fixture building is in parts: the fixtures check nothing")
	}
}

// TestNoRoofRisesPastTheCamera: a height mistyped in the map (300 m on a
// house at the south of the disc) rose through the camera's own plane,
// and the projection threw its corners 280,000 units out of a frame of
// 1,600; a taller one came back inside out. Nothing is drawn above
// tallest: every roof is above its own foot in the picture, on the pin
// too, where the camera aims at it.
func TestNoRoofRisesPastTheCamera(t *testing.T) {
	number := regexp.MustCompile(`[ML](-?[0-9.]+),(-?[0-9.]+)`)
	for _, radius := range []float64{MinRadius, MaxRadius, WidestRadius} {
		top := tallest(radius)
		for _, height := range []float64{300, 1000, 3659, 1e6} {
			for _, pinned := range []bool{false, true} {
				var sc scene
				for i := range 50 { // the houses it stands among
					sc.prisms = append(sc.prisms, box("", float64(i%10)*20-95, float64(i/10)*20+15, 10, 10, 9))
				}
				tower := box("", -5, -0.93*radius, 10, 10, height) // at the south of the disc
				if pinned {
					tower = box("", -5, -5, 10, 10, height)
				}
				// A part of it that stood wholly above what is drawn.
				crown := box("", -5, tower.outer.pts[0].y, 10, 10, height+10)
				crown.z0 = height
				sc.prisms = append(sc.prisms, tower, crown)
				pic := mustDraw(t, sc, radius)
				if pic.Pinned != pinned || pic.Buildings != 52 {
					t.Fatalf("radius %v, %v m: pinned %v among %d buildings", radius, height, pic.Pinned, pic.Buildings)
				}
				if height > top && (tower.z1 != top || crown.z1 != top || crown.z0 != top-1) {
					t.Errorf("radius %v: a %v m tower stands %v m and its crown from %v to %v, want them cut off at %v", radius, height, tower.z1, crown.z0, crown.z1, top)
				}
				target := 0.0
				if pinned {
					target = tower.z1
				}
				cam := newCamera(radius, target)
				for _, p := range sc.prisms {
					for _, q := range p.outer.pts {
						if foot, roof := cam.project(q.x, q.y, p.z0), cam.project(q.x, q.y, p.z1); !(roof.y < foot.y) {
							t.Fatalf("radius %v, %v m, pinned %v: a roof %v m up is drawn at %v, below its foot at %v", radius, height, pinned, p.z1, roof, foot)
						}
					}
				}
				svg := string(pic.SVG)
				if strings.Contains(svg, "Inf") || strings.Contains(svg, "NaN") {
					t.Fatalf("radius %v, %v m: the picture holds a number that is none", radius, height)
				}
				for _, m := range number.FindAllStringSubmatch(svg, -1) {
					for _, v := range m[1:] {
						if c, err := strconv.ParseFloat(v, 64); err != nil || math.Abs(c) > 4*Width {
							t.Fatalf("radius %v, %v m, pinned %v: a point at %v (%v), frames away from the picture", radius, height, pinned, v, err)
						}
					}
				}
			}
		}
	}
	// A real tower keeps its height: the tallest drawn at the closest
	// disc is over 200 m.
	if top := tallest(MinRadius); top < 200 || top > 250 {
		t.Errorf("tallest(%v) = %v", MinRadius, top)
	}
}

// TestAFootprintCutByATileEdgeIsOneBuilding: each tile draws its own side
// of a footprint on its edge, and the half the pin was not in used to be
// drawn as any other building.
func TestAFootprintCutByATileEdgeIsOneBuilding(t *testing.T) {
	sc := edgeScene(t)
	pic := mustDraw(t, sc, MinRadius)
	if !pic.Pinned || pic.Buildings != 3 {
		t.Fatalf("pinned %v, buildings %d, want the pinned shop among 3 buildings", pic.Pinned, pic.Buildings)
	}
	wholes := map[*prism]bool{}
	for _, p := range sc.prisms {
		wholes[p.whole()] = true
		// The neighbour is the one on the ground south of the shop.
		neighbour := p.z0 == 0 && centroid(p.outer.pts).y < -9
		if p.pinned == neighbour {
			t.Errorf("prism at %v from %v m up: pinned %v", centroid(p.outer.pts), p.z0, p.pinned)
		}
	}
	if len(wholes) != 3 {
		t.Errorf("%d buildings among the six halves, want 3", len(wholes))
	}
	// The whole shop is in the pinned colours: both its halves' roofs.
	if n := strings.Count(string(pic.SVG), `fill="`+colPinnedRoof+`"`); n != 4 {
		t.Errorf("%d pinned roofs drawn, want the shop's and the penthouse's two halves each", n)
	}
}

// TestACutJoinsTheOtherHalfNotItsNeighbour: two footprints on either side
// of a tile edge are one building when the cut edge of one covers at least
// half of the other's; a neighbour whose party wall ends on the tile edge
// meets the cut at a point, or overlaps it by a tile unit of rounding.
func TestACutJoinsTheOtherHalfNotItsNeighbour(t *testing.T) {
	half := func(x0, x1, y0, y1 float64, cut int) ring {
		r := ring{pts: []point{{x0, y0}, {x1, y0}, {x1, y1}, {x0, y1}}, cut: make([]bool, 4)}
		r.cut[cut] = true
		return r
	}
	fr := newFrame(Pin{45, 16})
	joined := func(a, b ring) bool {
		pa, pb := &prism{outer: a, z1: 9}, &prism{outer: b, z1: 9}
		if _, err := joinParts(t.Context(), []*prism{pa, pb}, fr); err != nil {
			t.Fatal(err)
		}
		return pa.whole() == pb.whole()
	}
	west := half(-10, 0, 0, 10, 1) // its east edge is the cut
	cases := []struct {
		name  string
		other ring
		want  bool
	}{
		{"the other half", half(0, 10, 0.2, 10.1, 3), true}, // a tile unit of rounding
		{"a neighbour behind a party wall", half(0, 10, 10, 20, 3), false},
		{"a neighbour overlapping by the rounding", half(0, 10, 9.7, 20, 3), false},
		{"a half across another edge", half(-10, 0, 10, 20, 0), false},
		{"a building along the same line further on", half(0, 10, 40, 50, 3), false},
	}
	for _, c := range cases {
		if got := joined(west, c.other); got != c.want {
			t.Errorf("%s: joined %v, want %v", c.name, got, c.want)
		}
		if got := joined(c.other, west); got != c.want {
			t.Errorf("%s, the other way round: joined %v, want %v", c.name, got, c.want)
		}
		if got := sharesCut(west, c.other); got != c.want {
			t.Errorf("%s: the reference says %v, want %v", c.name, got, c.want)
		}
	}
}

// sharesCut is what joinParts decided pair by pair until it compared only
// overlapping cut edges, kept as the reference it must agree with: the
// rings are parts of one footprint cut by a tile edge when a cut edge of
// each lies on the same line (a tile edge runs east or north) and one
// covers at least half of the other.
func sharesCut(a, b ring) bool {
	const eps = cutEps
	span := func(a0, a1, b0, b1 float64) (over, shorter float64) {
		a0, a1 = min(a0, a1), max(a0, a1)
		b0, b1 = min(b0, b1), max(b0, b1)
		return min(a1, b1) - max(a0, b0), min(a1-a0, b1-b0)
	}
	covers := func(over, shorter float64) bool { return shorter > eps && over >= shorter/2 }
	na, nb := len(a.pts), len(b.pts)
	for i, p := range a.pts {
		if !a.cut[i] {
			continue
		}
		q := a.pts[(i+1)%na]
		for j, r := range b.pts {
			if !b.cut[j] {
				continue
			}
			s := b.pts[(j+1)%nb]
			switch {
			case math.Abs(p.x-q.x) < eps && math.Abs(r.x-s.x) < eps && math.Abs(p.x-r.x) < eps: // both along one north-south edge
				if covers(span(p.y, q.y, r.y, s.y)) {
					return true
				}
			case math.Abs(p.y-q.y) < eps && math.Abs(r.y-s.y) < eps && math.Abs(p.y-r.y) < eps: // both along one east-west edge
				if covers(span(p.x, q.x, r.x, s.x)) {
					return true
				}
			}
		}
	}
	return false
}

// TestABuildingDoesNotRunOnBehindTheCamera: a hall whose centre is in the
// disc and whose far end is south of the camera used to be projected
// through the camera's own plane, its south end landing above the picture.
func TestABuildingDoesNotRunOnBehindTheCamera(t *testing.T) {
	// 20 m wide, from 40 m north of the pin to 900 m south of it; the
	// points along its north wall keep its centre (their mean) in the disc.
	pts := []point{{-10, -900}, {10, -900}}
	for x := 10.0; x >= -10; x-- {
		pts = append(pts, point{x, 40})
	}
	hall := &prism{outer: ring{pts: pts, cut: make([]bool, len(pts))}, z1: 9}
	if c := centroid(pts); math.Hypot(c.x, c.y) > MinRadius {
		t.Fatalf("the hall's centre %v is outside the disc", c)
	}
	pic := mustDraw(t, scene{prisms: []*prism{hall}}, MinRadius)
	if pic.Buildings != 1 {
		t.Fatalf("buildings = %d", pic.Buildings)
	}
	south, cuts := math.Inf(1), 0
	for i, p := range hall.outer.pts {
		south = math.Min(south, p.y)
		if hall.outer.cut[i] {
			cuts++
		}
	}
	if south != southEdge(MinRadius) || cuts != 1 {
		t.Errorf("the hall reaches %v m with %d cut edges, want it cut once at %v", south, cuts, southEdge(MinRadius))
	}
	svg := string(pic.SVG)
	if strings.Contains(svg, "Inf") || strings.Contains(svg, "NaN") {
		t.Fatalf("the picture holds a number that is none:\n%s", svg)
	}
	// Nothing of it is drawn above the frame: the first path is the
	// ground, the rest the hall.
	prisms := svg[strings.Index(svg, `"/>`):]
	for _, m := range regexp.MustCompile(`[ML](-?[0-9.]+),(-?[0-9.]+)`).FindAllStringSubmatch(prisms, -1) {
		if y, err := strconv.ParseFloat(m[2], 64); err != nil || y < -Height {
			t.Fatalf("a point of the hall at y=%v (%v)", m[2], err)
		}
	}

	// A ring that stays north of the line is left alone.
	north := ring{pts: []point{{0, 0}, {10, 0}, {10, 10}}, cut: make([]bool, 3)}
	if got, ok := north.northOf(-5); !ok || len(got.pts) != 3 {
		t.Errorf("a ring north of the line was cut: %v", got)
	}
	if _, ok := north.northOf(50); ok {
		t.Error("a ring south of the line survived")
	}
}

func TestGunzipRefusesATileThatUnpacksTooLarge(t *testing.T) {
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	_, _ = zw.Write(make([]byte, 1000))
	_ = zw.Close()
	if out, err := gunzip(packed.Bytes(), 1000); err != nil || len(out) != 1000 {
		t.Fatalf("a tile at the limit: %d bytes, %v", len(out), err)
	}
	if _, err := gunzip(packed.Bytes(), 999); err == nil {
		t.Fatal("a tile over the limit was unpacked")
	}
	plain := []byte("not gzipped")
	if out, err := gunzip(plain, len(plain)); err != nil || !bytes.Equal(out, plain) {
		t.Fatalf("a tile that is not gzipped: %q, %v", out, err)
	}
	if _, err := gunzip(plain, len(plain)-1); err == nil {
		t.Fatal("a tile over the limit that is not gzipped was taken")
	}
}

// TestATileFileLargerThanAnyTileIsNotRead: a directory's tile file is
// refused for its size before it is read.
func TestATileFileLargerThanAnyTileIsNotRead(t *testing.T) {
	src := FSTiles(fstest.MapFS{
		"14-1-1.pbf": {Data: make([]byte, maxTileBytes+1)},
		"14-1-2.pbf": {Data: []byte("tile")},
	})
	if _, err := src.Tile(t.Context(), 14, 1, 1); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file of %d bytes: %v, want refused", maxTileBytes+1, err)
	}
	if data, err := src.Tile(t.Context(), 14, 1, 2); err != nil || string(data) != "tile" {
		t.Errorf("a small file: %q, %v", data, err)
	}
	if _, err := src.Tile(t.Context(), 14, 9, 9); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
}

// TestErrorsSayEachThingOnce: an error from a tile named the package and
// the tile once for each layer it passed through ("birdseye: tile
// 14/8900/5900: birdseye: malformed vector tile"). Each now names them
// once, ErrTooComplex first since it names the package itself.
func TestErrorsSayEachThingOnce(t *testing.T) {
	pin := pinAt(8900, 5900, 2000, 2000)
	from := func(tile []byte) Tiles {
		return tilesFunc(func(_ context.Context, z, x, y int) ([]byte, error) {
			if x == 8900 && y == 5900 {
				return tile, nil
			}
			return nil, fs.ErrNotExist
		})
	}
	building := func(field int, n int) []byte {
		l := pb{}.uint(15, 2).bytes(1, []byte("building")).uint(5, 4096)
		for range n {
			l = l.bytes(field, nil)
		}
		return gzipTile(l)
	}
	big := FSTiles(fstest.MapFS{"14-8900-5900.pbf": {Data: make([]byte, maxTileBytes+1)}})
	for _, c := range []struct {
		name string
		src  Tiles
		want string
	}{
		{"a malformed tile", from([]byte{0x1a, 0x05, 0x0a}), "birdseye: tile 14/8900/5900: malformed vector tile"},
		{"a tile too large", big, "birdseye: tile 14/8900/5900: read 14-8900-5900.pbf: 8388609 bytes, more than 8388608"},
		{"a layer too large", from(building(2, maxLayerFeatures+1)), ErrTooComplex.Error() +
			`: layer "building" holds 65537 features, 0 keys and 0 values, more than 65536, 4096 or 65536 (tile 14/8900/5900)`},
	} {
		_, err := Render(t.Context(), c.src, pin)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// TestAHostileTileIsRefusedCheaply: a tile of a few kilobytes of gzip can
// hold a footprint that laps a one-unit square a million times. Drawing
// it made 920 MB of copies and an 84 MB picture; the points a drawing
// decodes are bounded, so it is refused before its points are decoded.
func TestAHostileTileIsRefusedCheaply(t *testing.T) {
	const laps = maxScenePoints/4 + 1
	geometry := make([]uint32, 0, 3+1+laps*8+1)
	geometry = append(geometry, 1|1<<3, zz(2000), zz(2000), 2|uint32(laps*4)<<3)
	for range laps {
		geometry = append(geometry, zz(1), 0, 0, zz(1), zz(-1), 0, 0, zz(-1))
	}
	geometry = append(geometry, 7|1<<3)
	tile := gzipTile(pb{}.uint(15, 2).bytes(1, []byte("building")).uint(5, 4096).
		bytes(2, pb{}.uint(3, uint64(geomPolygon)).packed(4, geometry...)))
	src := tilesFunc(func(_ context.Context, z, x, y int) ([]byte, error) {
		if x == 8900 && y == 5900 {
			return tile, nil
		}
		return nil, fs.ErrNotExist
	})
	var err error
	// The pin in the middle of the tile, on the footprint.
	mb := allocatedMB(func() {
		_, err = RenderWith(t.Context(), src, pinAt(8900, 5900, 2000, 2000), Options{DrawSparse: true})
	})
	if !errors.Is(err, ErrTooComplex) {
		t.Fatalf("a tile of %d bytes lapping a square %d times: %v, want ErrTooComplex", len(tile), laps, err)
	}
	if mb > 32 {
		t.Errorf("refusing it allocated %.0f MB", mb)
	}
}

// TestALayerIsBoundedBeforeItIsDecoded: a tile of 16 KB gzipped held 8 MB
// of empty building features, which decoding made 933 MB of (532 MB at
// once). A layer that holds more features, keys or values than any map
// does is refused before they are decoded, and a layer the picture does
// not read is not decoded, wherever its name stands.
func TestALayerIsBoundedBeforeItIsDecoded(t *testing.T) {
	layerOf := func(name string, field int, n int, nameLast bool) pb {
		l := pb{}.uint(15, 2).uint(5, 4096)
		if !nameLast {
			l = l.bytes(1, []byte(name))
		}
		for range n {
			l = l.bytes(field, nil)
		}
		if nameLast {
			l = l.bytes(1, []byte(name))
		}
		return l
	}
	empty := gzipTile(layerOf("building", 2, (8<<20)/2-16, false))
	var err error
	if mb := allocatedMB(func() { _, err = decodeTile(empty, layers) }); mb > 40 {
		t.Errorf("refusing %d bytes of empty features allocated %.0f MB", len(empty), mb)
	}
	if !errors.Is(err, ErrTooComplex) {
		t.Errorf("8 MB of empty features: %v, want ErrTooComplex", err)
	}
	src := tilesFunc(func(context.Context, int, int, int) ([]byte, error) { return empty, nil })
	if _, err := Render(t.Context(), src, pinAt(8900, 5900, 2000, 2000)); !errors.Is(err, ErrTooComplex) {
		t.Errorf("drawing over such tiles: %v, want ErrTooComplex", err)
	}

	for _, c := range []struct {
		field, bound int
	}{{2, maxLayerFeatures}, {3, maxLayerKeys}, {4, maxLayerValues}} {
		if _, err := decodeTile(pb{}.bytes(3, layerOf("building", c.field, c.bound, false)), layers); err != nil {
			t.Errorf("field %d: a layer at the bound: %v", c.field, err)
		}
		if _, err := decodeTile(pb{}.bytes(3, layerOf("building", c.field, c.bound+1, false)), layers); !errors.Is(err, ErrTooComplex) {
			t.Errorf("field %d: a layer past the bound: %v, want ErrTooComplex", c.field, err)
		}
	}

	// 8 MB of keys in a layer the picture does not read, named last.
	keys := gzipTile(layerOf("poi", 3, (8<<20)/2-16, true))
	if mb := allocatedMB(func() { _, err = decodeTile(keys, layers) }); err != nil || mb > 40 {
		t.Errorf("a layer not read, named after 8 MB of keys: %v, %.0f MB allocated", err, mb)
	}
}

func TestDecodeTileRefusesWhatCannotBeDrawn(t *testing.T) {
	feature := pb{}.packed(2, 0, 0).uint(3, 3).packed(4, square(100, 200, 50)...)
	layerOf := func(name string, extent uint64, feature pb) pb {
		return pb{}.bytes(3, pb{}.uint(15, 2).bytes(1, []byte(name)).bytes(2, feature).
			bytes(3, []byte("render_height")).bytes(4, pb{}.uint(4, 12)).uint(5, extent))
	}
	if _, err := decodeTile(layerOf("building", 4096, feature), layers); err != nil {
		t.Fatalf("a good tile: %v", err)
	}
	if _, err := decodeTile(layerOf("building", 0, feature), layers); !errors.Is(err, errMalformed) {
		t.Errorf("an extent of 0: %v", err)
	}
	if _, err := decodeTile(layerOf("poi", 0, feature), layers); err != nil {
		t.Errorf("a layer the picture does not read: %v", err)
	}
	// A geometry that is not whole commands is refused with the tile, near
	// the pin or not: an unknown command, a LineTo with fewer parameters
	// than it says. The box was read past such a command as though it had
	// parameters, and only a feature near the pin was refused.
	for _, geometry := range [][]uint32{
		append(square(100, 200, 50), 3|1<<3, 0, 0),
		{1 | 1<<3, zz(100), zz(200), 2 | 3<<3, zz(50), 0, zz(0)},
		{1 | 1<<3, zz(100)},
	} {
		bad := pb{}.packed(2, 0, 0).uint(3, 3).packed(4, geometry...)
		if _, err := decodeTile(layerOf("building", 4096, bad), layers); !errors.Is(err, errMalformed) {
			t.Errorf("geometry %v: %v", geometry, err)
		}
	}
	for _, tags := range [][]uint32{{1, 0}, {0, 1}, {1 << 31, 0}, {0, 1<<32 - 1}} {
		bad := pb{}.packed(2, tags...).uint(3, 3).packed(4, square(100, 200, 50)...)
		if _, err := decodeTile(layerOf("building", 4096, bad), layers); !errors.Is(err, errMalformed) {
			t.Errorf("tags %v: %v", tags, err)
		}
	}
}

// TestWhatIsCutSouthIsBelowTheFrame: the cut at southEdge takes nothing
// out of a picture. Wherever a fixture footprint runs south of the line,
// even its roof there is below the frame's bottom edge (with the camera
// aimed at the ground, its highest aim).
func TestWhatIsCutSouthIsBelowTheFrame(t *testing.T) {
	cut := 0
	for _, p := range places {
		sc, _, err := loadScene(t.Context(), fixtures, p.Pin, MaxRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		for _, radius := range []float64{placeRadius(sc.prisms), MinRadius, 360} {
			cam := newCamera(radius, 0)
			for _, pr := range sc.prisms {
				if c := centroid(pr.outer.pts); math.Hypot(c.x, c.y) > radius {
					continue
				}
				for _, q := range pr.outer.pts {
					if q.y >= southEdge(radius) {
						continue
					}
					cut++
					if at := cam.project(q.x, q.y, pr.z1); at.y <= Height {
						t.Errorf("%s at %v m: a roof %v m up at %v is cut inside the frame (%v)", p.Name, radius, pr.z1, q, at)
					}
				}
			}
		}
	}
	if cut == 0 {
		t.Error("no fixture footprint runs south of the line: the test checks nothing")
	}
	t.Logf("%d footprint points south of the line, all below the frame", cut)
}

// TestTheDiscCutsAsClippingWould: the disc keeps a ring wholly inside it
// and drops a ring or line whose box misses it without clipping either,
// and gives exactly what clipping gave, for every ground ring and line of
// every fixture place, at the place's own radius and at the narrowest.
func TestTheDiscCutsAsClippingWould(t *testing.T) {
	within, missed, clipped := 0, 0, 0
	for _, p := range places {
		sc, _, err := loadScene(t.Context(), fixtures, p.Pin, MaxRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		for _, radius := range []float64{placeRadius(sc.prisms), MinRadius} {
			d := newDisc(radius)
			cut := &work{ctx: t.Context(), limit: math.MaxInt, what: "points"}
			for _, pt := range sc.patches {
				for _, r := range pt.rings {
					switch {
					case misses(r, d.radius):
						missed++
					case d.within(r):
						within++
					default:
						clipped++
					}
					got, err := d.clip(r, cut)
					want, err2 := clipConvex(r, d.polygon, cut)
					if err != nil || err2 != nil {
						t.Fatal(err, err2)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("%s at %v m: the disc cuts a ring to %v, clipping to %v", p.Name, radius, got, want)
					}
				}
			}
			for _, s := range sc.strokes {
				got, err := d.cutLine(s.pts, cut)
				if err != nil {
					t.Fatal(err)
				}
				want := clipLineCircle(s.pts, d.inner)
				if len(got) != len(want) {
					t.Fatalf("%s at %v m: the disc cuts a line to %d pieces, clipping to %d", p.Name, radius, len(got), len(want))
				}
				for i := range got {
					if !slices.Equal(got[i], want[i]) {
						t.Fatalf("%s at %v m: the disc cuts a line to %v, clipping to %v", p.Name, radius, got[i], want[i])
					}
				}
			}
		}
	}
	if within == 0 || missed == 0 || clipped == 0 {
		t.Fatalf("%d rings within, %d missed, %d clipped: the test compares too little", within, missed, clipped)
	}
	t.Logf("%d ground rings within the disc, %d missing it, %d clipped", within, missed, clipped)
}

// TestOnlyPolygonsThatCanDrawAreConverted: a feature near the pin can
// hold a whole block's buildings (central Zagreb's scene was 10,591
// footprints, out to 2 km, for a disc of 400 m). A polygon is converted
// when its box meets the disc of the reach around the pin, or when it
// reaches a side of its tile, where it may be one part of a footprint
// cut in two whose other part is nearer.
func TestOnlyPolygonsThatCanDrawAreConverted(t *testing.T) {
	const extent = 4096
	id := tileID{8900, 5900}
	n := float64(int(1) << Zoom)
	// The pin in the middle of the tile.
	wx, wy := (float64(id.x)+0.5)/n, (float64(id.y)+0.5)/n
	fr := newFrame(Pin{Lat: math.Atan(math.Sinh(math.Pi*(1-2*wy))) * 180 / math.Pi, Lng: wx*360 - 180})
	tr := newTileReader(fr, id, extent, 460)
	unit := tr.u * fr.scale // metres a tile unit
	at := func(east, north, size float64) []tpoint {
		c := fr.fromLocal(tr.ox, tr.oy, tr.u, point{east, north})
		s := size / unit
		return []tpoint{{c.x, c.y}, {c.x + s, c.y}, {c.x + s, c.y + s}, {c.x, c.y + s}}
	}
	cases := []struct {
		name string
		pts  []tpoint
		want bool
	}{
		{"on the pin", at(0, 0, 10), true},
		{"inside the reach", at(300, 300, 10), true},
		{"in the square's corner, outside the disc", at(400, 400, 10), false},
		{"far off", at(-800, 0, 10), false},
		{"far off on the tile's west side", []tpoint{{0, 100}, {20, 100}, {20, 120}, {0, 120}}, true},
		{"far off on the tile's south side", []tpoint{{100, extent - 20}, {120, extent - 20}, {120, extent}, {100, extent}}, true},
	}
	for _, c := range cases {
		if got := tr.wanted(c.pts); got != c.want {
			t.Errorf("%s: wanted = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestReverseKeepsEachCutFlagOnItsEdge: a ring turned the other way in
// place keeps its points and the cut flag of each edge on that edge.
func TestReverseKeepsEachCutFlagOnItsEdge(t *testing.T) {
	pts := []point{{0, 0}, {10, 0}, {10, 10}, {5, 15}, {0, 10}}
	r := ring{pts: slices.Clone(pts), cut: []bool{true, false, false, true, false}}
	edges := map[[2]point]bool{}
	for i := range pts {
		edges[[2]point{pts[i], pts[(i+1)%len(pts)]}] = r.cut[i]
	}
	r.reverse()
	if !slices.Equal(r.pts, []point{{0, 10}, {5, 15}, {10, 10}, {10, 0}, {0, 0}}) {
		t.Fatalf("reversed points %v", r.pts)
	}
	for i := range r.pts {
		a, b := r.pts[i], r.pts[(i+1)%len(r.pts)]
		if r.cut[i] != edges[[2]point{b, a}] {
			t.Errorf("edge %v-%v: cut %v, want %v as it was from %v to %v", a, b, r.cut[i], edges[[2]point{b, a}], b, a)
		}
	}
}

// TestJoinPartsJoinsWhatComparingEveryPairJoined: joinParts compares only
// the cuts that overlap on one tile edge, and joins the footprints into
// exactly the buildings comparing every pair of cut footprints did, in
// every fixture place.
func TestJoinPartsJoinsWhatComparingEveryPairJoined(t *testing.T) {
	buildings := func(prisms []*prism) []int { // each prism's building, as the first prism of it
		first := map[*prism]int{}
		out := make([]int, len(prisms))
		for i, p := range prisms {
			if _, ok := first[p.whole()]; !ok {
				first[p.whole()] = i
			}
			out[i] = first[p.whole()]
		}
		return out
	}
	joined := 0
	for _, p := range places {
		sc, _, err := loadScene(t.Context(), fixtures, p.Pin, WidestRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		got := buildings(sc.prisms)
		for _, pr := range sc.prisms {
			pr.of = nil
		}
		var cut []*prism
		for _, pr := range sc.prisms {
			if pr.outer.hasCut() {
				cut = append(cut, pr)
			}
		}
		for i, a := range cut {
			for _, b := range cut[i+1:] {
				if wa, wb := a.whole(), b.whole(); wa != wb && sameHeights(a, b) && sharesCut(a.outer, b.outer) {
					wb.of = wa
				}
			}
		}
		want := buildings(sc.prisms)
		if !slices.Equal(got, want) {
			t.Errorf("%s: joinParts makes other buildings than comparing every pair", p.Name)
		}
		for i, b := range want {
			if b != i {
				joined++
			}
		}
	}
	if joined == 0 {
		t.Fatal("no fixture footprint is joined: the test compares nothing")
	}
}

// TestJoiningAndOrderingAreBounded: footprints a hostile tile lays along
// one tile edge, or in one line from the camera, make every pair one to
// compare. Joining and ordering them give up once the context is done,
// and refuse more of them than a drawing takes.
func TestJoiningAndOrderingAreBounded(t *testing.T) {
	fr := newFrame(Pin{45, 16})
	along := func(n int) []*prism { // n footprints cut along one tile edge, all overlapping
		out := make([]*prism, n)
		for i := range out {
			p := box("", 100, 0, 10, 10, 9)
			p.outer.cut[1] = true // the east edge, at x = 110
			out[i] = p
		}
		return out
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := joinParts(done, along(maxCutPrisms), fr); !errors.Is(err, context.Canceled) {
		t.Errorf("joining with a context done: %v", err)
	}
	if _, err := joinParts(t.Context(), along(maxCutPrisms+1), fr); !errors.Is(err, ErrTooComplex) {
		t.Errorf("joining %d footprints on tile edges: %v, want ErrTooComplex", maxCutPrisms+1, err)
	}
	if _, err := joinParts(t.Context(), along(100), fr); err != nil {
		t.Errorf("joining a hundred: %v", err)
	}

	// Cut edges that all overlap, of footprints of as many heights: every
	// pair is a step, and none joins.
	heights := func(n int) []*prism {
		out := along(n)
		for i, p := range out {
			p.z1 += float64(i)
		}
		return out
	}
	if _, err := joinParts(done, heights(2000), fr); !errors.Is(err, context.Canceled) {
		t.Errorf("joining footprints of many heights with a context done: %v", err)
	}
	if steps, err := joinParts(t.Context(), heights(2000), fr); !errors.Is(err, ErrTooComplex) || steps > maxJoinSteps+1 {
		t.Errorf("joining 2,000 footprints of as many heights along one tile edge: %v after %d steps, want ErrTooComplex", err, steps)
	}
	// Two footprints whose 20,000 cut edges each interleave along one tile
	// edge, touching end to end: no cut edge overlaps another, so there
	// is nothing to compare. Comparing every cut edge of the one with
	// every cut edge of the other was 400 million comparisons.
	a, b := comb(20000, 0), comb(20000, 1)
	if steps, err := joinParts(t.Context(), []*prism{a, b}, fr); err != nil || steps != 0 || a.whole() == b.whole() {
		t.Errorf("two interleaved combs: %d steps, %v, joined %v", steps, err, a.whole() == b.whole())
	}

	column := func(n int) []*prism { // n footprints north of the camera, one behind another
		out := make([]*prism, n)
		for i := range out {
			out[i] = box("", -5, float64(i)*0.01, 10, 10, 9)
		}
		return out
	}
	foot := point{0, -520}
	if _, err := order(done, column(2000), foot); !errors.Is(err, context.Canceled) {
		t.Errorf("ordering with a context done: %v", err)
	}
	if _, err := order(t.Context(), column(3000), foot); !errors.Is(err, ErrTooComplex) {
		t.Errorf("ordering %d footprints in one line: %v, want ErrTooComplex", 3000, err)
	}
}

// TestEveryPartPointsAtItsBuilding: a part joined to another before that
// one was joined to a third pointed at its building through the other,
// so whole walked a chain as long as the joins made it, every time every
// later stage asked. joinParts leaves every part pointing at its
// building: here Q is joined to P along one tile edge, then P to R along
// another.
func TestEveryPartPointsAtItsBuilding(t *testing.T) {
	square := func(x0, y0, x1, y1 float64, cut ...int) *prism {
		p := &prism{outer: ring{pts: []point{{x0, y0}, {x1, y0}, {x1, y1}, {x0, y1}}, cut: make([]bool, 4)}, z1: 9}
		for _, c := range cut {
			p.outer.cut[c] = true
		}
		return p
	}
	p := square(-10, -10, 0, 0, 1, 2) // cut along its east and north edges
	q := square(0, -10, 10, 0, 3)     // east of P, cut along its west edge
	r := square(-10.1, 0, 0, 10, 0)   // north of P, cut along its south edge, from a little further west
	prisms := []*prism{p, q, r}
	if _, err := joinParts(t.Context(), prisms, newFrame(Pin{45, 16})); err != nil {
		t.Fatal(err)
	}
	for _, pr := range prisms {
		if pr.whole() != r {
			t.Fatal("the three parts are not one building")
		}
		if pr.of != nil && pr.of.of != nil {
			t.Errorf("a part points at its building through another")
		}
	}
	for _, pl := range places {
		sc, _, err := loadScene(t.Context(), fixtures, pl.Pin, WidestRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		for _, pr := range sc.prisms {
			if pr.of != nil && pr.of.of != nil {
				t.Fatalf("%s: a part points at its building through another", pl.Name)
			}
		}
	}
}

// comb is a footprint of the given teeth west of x = 110 m whose cut
// edges, one a tooth, lie along x = 110 at [2k+offset, 2k+offset+0.8].
func comb(teeth int, offset float64) *prism {
	var r ring
	for k := range teeth {
		y := 2*float64(k) + offset
		r.pts = append(r.pts, point{110, y}, point{110, y + 0.8}, point{100, y + 0.8}, point{100, y + 2})
		r.cut = append(r.cut, true, false, false, false)
	}
	r.pts = append(r.pts, point{90, 2*float64(teeth) + offset}, point{90, offset})
	r.cut = append(r.cut, false, false)
	return &prism{outer: r, z1: 9, guessed: true}
}

// TestHostileCutsAreDrawnInTime: two tiles of 2.4 KB gzipped hold a
// footprint each whose cut edges, 43,000 of them, interleave along the
// tile edge between them. Comparing every cut edge of the one with every
// cut edge of the other took 8.6 seconds, as one step whatever the
// context said. Now only overlapping cut edges are compared (each
// footprint's own, 21 deep), each comparison a step that counts against
// maxJoinSteps and the context.
func TestHostileCutsAreDrawnInTime(t *testing.T) {
	const passes = 21
	// combRing is a ring of passes runs of teeth over the tile's side at
	// x = side, one tooth every two units from y = yoff, the teeth
	// pointing out of the tile (dir) and the ring closed inside it.
	combRing := func(side, dir, yoff float64) []uint32 {
		in, out := side-2*dir, side+2*dir
		var pts [][2]int32
		for p := range passes {
			for i := range 2047 {
				k := i
				if p%2 == 1 {
					k = 2046 - i
				}
				y := 2*float64(k) + yoff
				tooth := [][2]float64{{in, y}, {out, y}, {out, y + 1}, {in, y + 1}}
				if p%2 == 1 {
					slices.Reverse(tooth)
				}
				for _, q := range tooth {
					pts = append(pts, [2]int32{int32(q[0]), int32(q[1])})
				}
			}
		}
		back := int32(side - 96*dir)
		pts = append(pts, [2]int32{back, pts[len(pts)-1][1]}, [2]int32{back, int32(yoff)})
		tp := make([]tpoint, len(pts))
		for i, q := range pts {
			tp[i] = tpoint{float64(q[0]), float64(q[1])}
		}
		if area(tp) < 0 {
			slices.Reverse(pts)
		}
		g := []uint32{1 | 1<<3, zz(pts[0][0]), zz(pts[0][1]), 2 | uint32(len(pts)-1)<<3}
		for i := 1; i < len(pts); i++ {
			g = append(g, zz(pts[i][0]-pts[i-1][0]), zz(pts[i][1]-pts[i-1][1]))
		}
		return append(g, 7|1<<3)
	}
	building := func(g []uint32) []byte {
		return gzipTile(pb{}.uint(15, 2).bytes(1, []byte("building")).uint(5, 4096).
			bytes(2, pb{}.uint(3, uint64(geomPolygon)).packed(4, g...)))
	}
	west, east := building(combRing(4096, 1, 0)), building(combRing(0, -1, 1))
	src := tilesFunc(func(_ context.Context, z, x, y int) ([]byte, error) {
		switch {
		case x == 8900 && y == 5900:
			return west, nil
		case x == 8901 && y == 5900:
			return east, nil
		}
		return nil, fs.ErrNotExist
	})
	pin := pinAt(8901, 5900, 0, 2048)
	sc, _, err := loadScene(t.Context(), src, pin, MaxRadius+reachMargin)
	if err != nil {
		t.Fatal(err)
	}
	cuts := 0
	for _, p := range sc.prisms {
		p.of = nil
		for _, c := range p.outer.cut {
			if c {
				cuts++
			}
		}
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := joinParts(done, sc.prisms, newFrame(pin)); !errors.Is(err, context.Canceled) {
		t.Errorf("joining them with a context done: %v", err)
	}
	for _, p := range sc.prisms {
		p.of = nil
	}
	if steps, err := joinParts(t.Context(), sc.prisms, newFrame(pin)); err != nil || steps > maxJoinSteps || cuts < 80000 {
		t.Errorf("%d footprints with %d cut edges: %d steps, %v", len(sc.prisms), cuts, steps, err)
	}
	if len(sc.prisms) != 2 || sc.prisms[0].whole() == sc.prisms[1].whole() {
		t.Errorf("%d footprints, joined %v: want the two combs apart", len(sc.prisms), sc.prisms[0].whole() == sc.prisms[len(sc.prisms)-1].whole())
	}
	// Drawn, the two combs write 1.7 million points, past
	// maxDrawnPoints: refused, where they were a picture of megabytes.
	if _, err := RenderWith(t.Context(), src, pin, Options{DrawSparse: true}); !errors.Is(err, ErrTooComplex) {
		t.Errorf("drawing the combs: %v, want ErrTooComplex", err)
	}
}

// TestACycleIsBrokenAtTheFarthestPrismLeft: order breaks a cycle by
// drawing the farthest prism not yet drawn, the lower index first at one
// distance. It looked at every prism left at every break; the heap must
// choose as that did.
func TestACycleIsBrokenAtTheFarthestPrismLeft(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 50 {
		n := 1 + r.IntN(200)
		prisms := make([]*prism, n)
		for i := range prisms {
			prisms[i] = &prism{dist: float64(r.IntN(20))} // many at one distance
		}
		h := &farthest{prisms: prisms, items: make([]int, n)}
		for i := range h.items {
			h.items[i] = i
		}
		heap.Init(h)
		done := make([]bool, n)
		for left := n; left > 0; left-- {
			want := -1
			for i := range prisms {
				if !done[i] && (want < 0 || prisms[i].dist > prisms[want].dist) {
					want = i
				}
			}
			if got := h.farthestLeft(done); got != want {
				t.Fatalf("broke a cycle at %d, want %d", got, want)
			}
			done[want] = true
			for i := range done { // and others are drawn meanwhile
				if !done[i] && r.IntN(8) == 0 {
					done[i] = true
					left--
				}
			}
		}
	}
}

// TestAFootprintOfManyPointsIsOrderedInTime: a footprint of 400,000
// points in an arc north of the pin pairs with a thousand boxes in front
// of it, and each pair's rays cross all of its edges. Counted as pairs,
// that was a thousand steps: under the bound, and too few to look at the
// context once. Counted as the points the rays cross, it is refused, and
// a context that is done stops it at once.
func TestAFootprintOfManyPointsIsOrderedInTime(t *testing.T) {
	const m = 400000
	arc := &prism{z1: 9}
	for i := range m / 2 {
		a := -1.2 + 2.4*float64(i)/(m/2)
		arc.outer.pts = append(arc.outer.pts, point{300 * math.Sin(a), 300*math.Cos(a) - 100})
	}
	for i := m/2 - 1; i >= 0; i-- {
		a := -1.2 + 2.4*float64(i)/(m/2)
		arc.outer.pts = append(arc.outer.pts, point{305 * math.Sin(a), 305*math.Cos(a) - 100})
	}
	arc.outer.cut = make([]bool, len(arc.outer.pts))
	scene := func() []*prism {
		out := []*prism{arc}
		for i := range 1000 {
			a := -1.0 + 2.0*float64(i)/1000
			out = append(out, box("", 150*math.Sin(a), 150*math.Cos(a)-100, 0.2, 0.2, 5))
		}
		return out
	}
	foot := point{0, -520}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := order(done, scene(), foot); !errors.Is(err, context.Canceled) {
		t.Errorf("ordering it with a context done: %v", err)
	}
	if _, err := order(t.Context(), scene(), foot); !errors.Is(err, ErrTooComplex) {
		t.Errorf("ordering it: %v, want ErrTooComplex", err)
	}
}

// TestABuildingIsDrawnWholeOrNotAtAll: whether a building is in the disc
// was decided part by part, by each part's centre, so a footprint a tile
// edge cut in two near the disc's edge was drawn in part, the drawn
// part's cut edge, without a wall, facing the camera. Every part of a
// building in the disc is drawn, in every fixture place.
func TestABuildingIsDrawnWholeOrNotAtAll(t *testing.T) {
	across := 0
	for _, p := range places {
		sc, _, err := loadScene(t.Context(), fixtures, p.Pin, MaxRadius+reachMargin)
		if err != nil {
			t.Fatal(err)
		}
		for _, radius := range []float64{placeRadius(sc.prisms), 360} {
			drawn := map[*prism]bool{}
			for _, pr := range inDisc(sc.prisms, radius) {
				drawn[pr] = true
			}
			type count struct{ parts, drawn, centred int }
			buildings := map[*prism]*count{}
			for _, pr := range sc.prisms {
				c := buildings[pr.whole()]
				if c == nil {
					c = &count{}
					buildings[pr.whole()] = c
				}
				c.parts++
				if drawn[pr] {
					c.drawn++
				}
				if m := centroid(pr.outer.pts); math.Hypot(m.x, m.y) <= radius {
					c.centred++
				}
			}
			for _, c := range buildings {
				if c.drawn != 0 && c.drawn != c.parts {
					t.Errorf("%s at %.0f m: a building of %d parts is drawn in %d", p.Name, radius, c.parts, c.drawn)
				}
				if (c.drawn > 0) != (c.centred > 0) {
					t.Errorf("%s at %.0f m: a building with %d parts centred in the disc is drawn in %d", p.Name, radius, c.centred, c.drawn)
				}
				if c.centred > 0 && c.centred < c.parts {
					across++
				}
			}
		}
	}
	if across == 0 {
		t.Fatal("no fixture building lies across the disc's edge: the test checks nothing")
	}
	t.Logf("%d buildings across the disc's edge, drawn whole", across)
}
