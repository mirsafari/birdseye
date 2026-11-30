// Package birdseye draws the surroundings of a map pin as a picture: the
// buildings around it raised from their OpenStreetMap footprints and seen
// from above at an angle, over the parks, water and streets, as an SVG
// that a web page colours with its own theme. It is a cartographer's
// locator map, made per pin.
//
// The picture is a pure function of the vector tiles (the OpenMapTiles
// schema at Zoom), the pin and StyleVersion, so nothing needs storing: an
// app may draw on demand and keep what it drew. The package reads nothing
// but the Tiles it is given and uses only the standard library. Tiles come
// from a PMTiles archive (package pmtiles), a directory of tile files
// (DirTiles) or any fs.FS (FSTiles); package birdseyetest has fixtures.
//
// # What a page relies on
//
//   - The SVG holds one group with id "s" in a viewBox of Width by Height.
//     Show it through <svg viewBox="0 0 1600 1000"><use href="pic.svg#s"/></svg>,
//     so the page's CSS variables reach the referenced tree.
//   - Every colour is a CSS variable, --birdseye-ground, -road, -green,
//     -water, -roof, -wall-1 to -wall-3 (lit to shaded), -edge, and the
//     pinned building's -pinned-roof, -pinned-wall-1 to -3 and
//     -pinned-edge (ColorVariables lists them). Stylesheet holds defaults
//     that follow the reader's colour scheme; a page with a theme sets its
//     own.
//   - The camera aims at the point above the pin (on the pinned
//     building's roof when there is one), which lands at PinX and PinY of
//     the picture, so an HTML marker placed there stands on the pin.
//   - North is up. The same tiles, pin and StyleVersion give the same
//     bytes, on every architecture, so a hash of the SVG is a cache key
//     and an address version wherever the app runs.
//   - ErrNoTiles and ErrTooSparse say when there is no picture worth
//     showing, and none comes with them (nor with ErrTooComplex, for tiles
//     a drawing refuses); a page then shows an ordinary
//     map (Options.DrawSparse is for a tool that wants to look at a sparse
//     place anyway). Any pin may be asked
//     for: one off the map (towards a pole, or not a number) is
//     ErrNoTiles, and no picture reads more than a few tiles. Pin.OnMap
//     is that bound, for an app to hold a pin to when it is entered.
//
// # What an app relies on
//
// A drawing reads the tiles around the pin (four of them in most places),
// takes some milliseconds and allocates some megabytes on the way: 12 ms
// and 4 MB for a 59 KB picture of central Zagreb, 0.4 to 13 ms (4.5 ms
// the median) over 441 places in Croatia, on an Apple M5. An app that
// draws on demand therefore draws a pin once: views of a pin that is
// being drawn wait for that drawing instead of each starting their own,
// or a burst of first views is as many drawings at once. Render is safe
// to call from several goroutines at once, over one Tiles that is safe
// for concurrent use, as the package's sources are.
//
// Render takes a context and gives up, with the context's error, once it
// is done: between two tiles, and as it joins, cuts to the disc, orders
// and writes what it read, counting their work as they go. What a drawing
// holds and does is bounded too: tiles that hold more around the pin than
// any place does (broken or hostile ones; a tile of a few kilobytes can
// describe millions of points or features) are ErrTooComplex, past the
// features, keys and values of a layer, the points decoded, the
// footprints on tile edges and the comparisons of their cuts, the work of
// cutting the ground to the disc, the work of ordering, or the points the
// picture writes (a picture stays under some 7 MB), each far above what
// Croatia's densest drawing needs. A tile that holds a layer twice is
// malformed. Neither a drawing's time nor its memory follows what a tile
// claims. A Tiles answers a tile it does not hold with an
// error that is fs.ErrNotExist, as a file system does for a missing file,
// so FSTiles passes a missing file on as it is and a source of one's own
// says "missing" the way the standard library does.
//
// OpenStreetMap's data is under the ODbL and the OpenMapTiles schema under
// CC-BY: a page showing the picture credits "© OpenMapTiles
// © OpenStreetMap contributors".
package birdseye
