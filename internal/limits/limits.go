// Package limits holds the bounds birdseye and its tile sources share.
package limits

// TileBytes bounds a tile as it is stored and once unpacked: the densest
// tile of Croatia's archive is 115 KB gzipped and 160 KB unpacked, so a
// tile, or a directory entry that claims one, cannot ask for gigabytes.
const TileBytes = 8 << 20
