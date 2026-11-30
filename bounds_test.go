package birdseye

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// polygonTile is a tile of one layer holding one polygon of the given
// points in tile units, the ring turned to run as the format's outer
// rings do; tags, when given, are the layer's one key and value, which the
// polygon carries.
func polygonTile(layer string, tags pb, pts [][2]int32) []byte {
	var twice float64
	for i := range pts {
		a, b := pts[i], pts[(i+1)%len(pts)]
		twice += float64(a[0])*float64(b[1]) - float64(b[0])*float64(a[1])
	}
	if twice < 0 {
		for i, j := 0, len(pts)-1; i < j; i, j = i+1, j-1 {
			pts[i], pts[j] = pts[j], pts[i]
		}
	}
	geom := []uint32{1 | 1<<3, zz(pts[0][0]), zz(pts[0][1]), 2 | uint32(len(pts)-1)<<3}
	for i := 1; i < len(pts); i++ {
		geom = append(geom, zz(pts[i][0]-pts[i-1][0]), zz(pts[i][1]-pts[i-1][1]))
	}
	geom = append(geom, 7|1<<3)
	l := pb{}.uint(15, 2).bytes(1, []byte(layer)).uint(5, 4096)
	var f pb
	if tags != nil { // a key and a value, which the feature names
		l, f = append(l, tags...), f.packed(2, 0, 0)
	}
	return gzipTile(l.bytes(2, f.uint(3, uint64(geomPolygon)).packed(4, geom...)))
}

// lappingPark is a park whose ring laps the disc again and again: each
// lap runs perLap-1 points around a circle wider than the disc, then
// dips to the centre.
func lappingPark(perLap, laps int) []byte {
	const c, r = 2048.0, 2000.0
	pts := make([][2]int32, 0, perLap*laps)
	for range laps {
		for k := range perLap - 1 {
			a := -2 * math.Pi * float64(k) / float64(perLap-1)
			pts = append(pts, [2]int32{int32(c + r*math.Cos(a)), int32(c + r*math.Sin(a))})
		}
		pts = append(pts, [2]int32{c + 1, c + 1})
	}
	return polygonTile("park", pb{}.bytes(3, []byte("class")).bytes(4, pb{}.bytes(1, []byte("park"))), pts)
}

// oneTile is a source of one tile, at the tile pinAt(8900, 5900, …) is in.
func oneTile(tile []byte) Tiles {
	return tilesFunc(func(_ context.Context, _, x, y int) ([]byte, error) {
		if x == 8900 && y == 5900 {
			return tile, nil
		}
		return nil, fs.ErrNotExist
	})
}

// TestAGroundRingLappingTheDiscIsBounded: clipping a ring to the disc's 96
// sides adds a corner of the disc for every edge that comes back into it,
// so a park that laps the disc grew by the disc's corners each lap, under
// the scene's bound on points decoded. A tile of 7 KB drew 7.3 seconds
// past a 100 ms deadline into a picture of 189 MB, with a gigabyte of
// heap, and returned it. Cutting the ground is bounded now (maxCutWork,
// maxCutRing) and looks at the context.
func TestAGroundRingLappingTheDiscIsBounded(t *testing.T) {
	for _, c := range []struct {
		name         string
		perLap, laps int
	}{
		{"triangles", 4, 240000},
		{"octagons", 9, 100000},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := oneTile(lappingPark(c.perLap, c.laps))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var err error
			start := time.Now()
			mb := allocatedMB(func() {
				_, err = RenderWith(ctx, src, pinAt(8900, 5900, 2048, 2048), Options{DrawSparse: true})
			})
			if !errors.Is(err, ErrTooComplex) || mb > 300 {
				t.Errorf("%d laps of %d points: %v after %v, %.0f MB allocated; want ErrTooComplex within a few hundred MB",
					c.laps, c.perLap, err, time.Since(start), mb)
			}
		})
	}
}

// TestAHugeFootprintIsBounded: one footprint of a million points, in a
// tile of 19 KB, wrote a picture of 72 MB, 385 ms past a 50 ms deadline,
// and returned it: with one building, ordering has no pair to count, and
// writing counted nothing. Writing is bounded now (maxDrawnPoints).
func TestAHugeFootprintIsBounded(t *testing.T) {
	const n = 1000000 - 10
	pts := make([][2]int32, 0, n+2)
	for len(pts) < n {
		for x := int32(1300); x < 2800 && len(pts) < n; x++ {
			y := int32(1800)
			if x%2 == 1 {
				y = 2300
			}
			pts = append(pts, [2]int32{x, y})
		}
		pts = append(pts, [2]int32{2800, 2500}, [2]int32{1300, 2500})
	}
	tile := polygonTile("building", nil, pts)
	var err error
	mb := allocatedMB(func() {
		_, err = RenderWith(t.Context(), oneTile(tile), pinAt(8900, 5900, 2048, 2048), Options{DrawSparse: true})
	})
	if !errors.Is(err, ErrTooComplex) || mb > 300 {
		t.Errorf("a footprint of %d points in %d bytes: %v, %.0f MB allocated; want ErrTooComplex", len(pts), len(tile), err, mb)
	}
}

// TestWritingLooksAtTheContext: a drawing within its bounds stops writing
// once its context is done, rather than finishing the picture.
func TestWritingLooksAtTheContext(t *testing.T) {
	sc, _, err := loadScene(t.Context(), fixtures, places[1].Pin, WidestRadius+reachMargin) // Zagreb
	if err != nil {
		t.Fatal(err)
	}
	d := &drawing{disc: newDisc(WidestRadius), prisms: sc.prisms}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if svg, err := writeSVG(done, d, newCamera(WidestRadius, 0)); !errors.Is(err, context.Canceled) || svg != nil {
		t.Errorf("writing with a context done: %d bytes, %v", len(svg), err)
	}
}

// TestATileRepeatingALayerIsMalformed: the layer bounds held per layer,
// and the decoder kept the last of a repeated layer, so a tile of 16 KB
// repeating a layer of 65,536 empty features 63 times decoded every copy,
// 479 MB of them. A wanted layer twice makes the tile malformed.
func TestATileRepeatingALayerIsMalformed(t *testing.T) {
	layer := pb{}.uint(15, 2).bytes(1, []byte("building")).uint(5, 4096)
	for range maxLayerFeatures {
		layer = layer.bytes(2, nil)
	}
	var all pb
	for len(all)+len(layer)+8 < maxTileBytes {
		all = all.bytes(3, layer)
	}
	var err error
	mb := allocatedMB(func() { _, err = decodeTile(all, layers) })
	if !errors.Is(err, errMalformed) || mb > 64 {
		t.Errorf("a tile of %d bytes repeating a layer: %v, %.0f MB allocated; want malformed", len(all), err, mb)
	}
	// An unwanted layer repeated is no concern of the drawing's.
	other := pb{}.bytes(3, pb{}.uint(15, 2).bytes(1, []byte("poi")).uint(5, 4096))
	if _, err := decodeTile(append(other, other...), layers); err != nil {
		t.Errorf("an unwanted layer twice: %v", err)
	}
}

// TestALineInsideTheCircleIsOnePiece: the part of a segment ending at
// t = 1 was a + (b-a)*1, which can miss b in its last bit, so the next
// segment's part, starting at b, began a new piece: a line of 1,000
// points wholly inside the circle came back as 516 pieces.
func TestALineInsideTheCircleIsOnePiece(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	pts := make([]point, 1000)
	for i := range pts {
		pts[i] = point{r.Float64()*200 - 100, r.Float64()*200 - 100}
	}
	got := clipLineCircle(pts, 300)
	if len(got) != 1 || len(got[0]) != len(pts) {
		t.Fatalf("a line of %d points inside the circle: %d pieces", len(pts), len(got))
	}
	for i, p := range got[0] {
		if p != pts[i] {
			t.Fatalf("point %d moved from %v to %v", i, pts[i], p)
		}
	}
}
