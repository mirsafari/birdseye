// Package birdseyetest holds birdseye's fixtures for tests, its own and an
// app's: the zoom-14 tiles around eleven places in Croatia, embedded (about
// 700 KB, only in the test binaries that import this), and the places.
// fixtures/README.md says where the tiles come from.
package birdseyetest

import (
	"embed"
	"encoding/json"
	"io/fs"
	"slices"

	"github.com/mirsafari/birdseye"
)

//go:embed fixtures/tiles/*.pbf fixtures/places.json
var files embed.FS

// Tiles are the fixture tiles. Render answers ErrNoTiles away from Places.
func Tiles() birdseye.Tiles {
	sub, err := fs.Sub(files, "fixtures/tiles")
	if err != nil {
		panic(err)
	}
	return birdseye.FSTiles(sub)
}

// Place is a named pin the fixtures cover.
type Place struct {
	Name string
	Pin  birdseye.Pin
	Note string
}

// Places are the pins the fixtures cover, in a fixed order: Split (the pin
// on a building), Zagreb, Varaždin (the pin in a square) and Poreč, then
// seven harder cases, the last one too sparse for a picture.
//
// Places is the importing tests' copy: a test that changes it changes what
// it and the tests of its package after it read there, not what Named
// answers. It stays a variable so that Places[i] and range Places read as
// they did; AllPlaces is a copy of one's own.
var Places = AllPlaces()

// places is the package's own list, which nothing outside changes.
var places = load()

// AllPlaces is a fresh copy of the places, the caller's own.
func AllPlaces() []Place { return slices.Clone(places) }

// Named is the place of that name; it panics for a name not among them.
func Named(name string) Place {
	for _, p := range places {
		if p.Name == name {
			return p
		}
	}
	panic("birdseyetest: no place " + name)
}

func load() []Place {
	data, err := files.ReadFile("fixtures/places.json")
	if err != nil {
		panic(err)
	}
	var raw []struct {
		Name     string
		Lat, Lng float64
		Note     string
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(err)
	}
	out := make([]Place, len(raw))
	for i, r := range raw {
		out[i] = Place{r.Name, birdseye.Pin{Lat: r.Lat, Lng: r.Lng}, r.Note}
	}
	return out
}
