// Package pmtiles reads tiles from a PMTiles version 3 archive
// (github.com/protomaps/PMTiles, spec/v3), the single-file tile format
// Planetiler writes with --output=<name>.pmtiles. It reads from any
// io.ReaderAt, so the archive can be a file (Open) or bytes in the binary:
//
//	//go:embed croatia-z14.pmtiles
//	var archive string
//
//	tiles, err := pmtiles.New(strings.NewReader(archive))
//
// A Reader is a birdseye.Tiles and is safe for concurrent use. It keeps
// the root directory and the leaf directories it has read in memory; tiles
// are read when asked for, and come back as stored (gzipped for
// Planetiler's archives, which birdseye reads as they are). A tile the
// archive does not hold is an error that is fs.ErrNotExist, and one of
// more than 8 MB, which birdseye would refuse, is an error too.
package pmtiles

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/bits"
	"os"
	"sort"
	"sync"

	"github.com/mirsafari/birdseye/internal/limits"
	"github.com/mirsafari/birdseye/internal/unzip"
)

// Compression is how the archive stores its directories or its tiles.
type Compression uint8

const (
	CompressionUnknown Compression = 0
	CompressionNone    Compression = 1
	CompressionGzip    Compression = 2
	CompressionBrotli  Compression = 3
	CompressionZstd    Compression = 4
)

// TileType is what the tiles are; birdseye reads TileTypeMVT.
type TileType uint8

const (
	TileTypeUnknown TileType = 0
	TileTypeMVT     TileType = 1
)

// Header is the archive's fixed 127-byte header.
type Header struct {
	RootOffset, RootLength         uint64
	MetadataOffset, MetadataLength uint64
	LeafOffset, LeafLength         uint64
	DataOffset, DataLength         uint64
	AddressedTiles                 uint64
	TileEntries                    uint64
	TileContents                   uint64
	Clustered                      bool
	InternalCompression            Compression
	TileCompression                Compression
	TileType                       TileType
	MinZoom, MaxZoom               uint8
	// Bounds and centre in degrees.
	MinLon, MinLat, MaxLon, MaxLat float64
	CenterZoom                     uint8
	CenterLon, CenterLat           float64
}

const (
	headerLength = 127
	// rootWithin is how far into the archive the root directory ends at
	// the latest: the spec keeps the header and the root directory in the
	// first 16 KiB, so an archive can be opened with one read.
	rootWithin = 16384
	// maxTileRead bounds one tile read, so a damaged length cannot ask
	// for gigabytes: no more than birdseye reads of a tile.
	maxTileRead = limits.TileBytes
	// maxDirectoryBytes bounds a directory, packed and unpacked. A leaf
	// of Croatia's archive unpacks to 23 KB at most (4,096 entries); a
	// directory holds at most a quarter as many entries as bytes, each
	// kept in 24, so a bound on its bytes is a bound on what it costs.
	maxDirectoryBytes = 4 << 20
	// maxDepth is how many directories a lookup follows: the root and
	// leaves below it (the spec's writers use at most two levels).
	maxDepth = 4
	// leafCacheSize is how many leaf directories are kept, and
	// maxCachedEntries how many of their entries (24 MB of them) at most:
	// a bound on the leaves alone let 256 of the largest directories pile
	// up.
	leafCacheSize    = 256
	maxCachedEntries = 1 << 20
)

// ErrNotPMTiles is a file that does not start with a version 3 header.
var ErrNotPMTiles = errors.New("pmtiles: not a PMTiles v3 archive")

// Reader reads tiles from an archive.
type Reader struct {
	src    io.ReaderAt
	size   int64 // the archive's, or -1 when src does not tell (sizeOf)
	header Header
	root   []entry

	mu     sync.Mutex
	leaves map[uint64][]entry // by offset in the leaf section
	cached int                // the entries of the leaves kept
}

// New reads the archive's header and root directory. It refuses tile
// compression other than none or gzip, which birdseye cannot read.
func New(src io.ReaderAt) (*Reader, error) {
	r := &Reader{src: src, size: sizeOf(src), leaves: map[uint64][]entry{}}
	raw, err := r.read(0, headerLength, headerLength)
	if err != nil {
		return nil, fmt.Errorf("pmtiles: header: %w", err)
	}
	h, err := parseHeader(raw)
	if err != nil {
		return nil, err
	}
	switch h.TileCompression {
	case CompressionUnknown, CompressionNone, CompressionGzip:
	default:
		return nil, fmt.Errorf("pmtiles: tile compression %d: birdseye reads gzip or none", h.TileCompression)
	}
	if h.RootLength > rootWithin || h.RootOffset > rootWithin-h.RootLength {
		return nil, fmt.Errorf("pmtiles: a root directory of %d bytes at %d does not end within the first %d bytes", h.RootLength, h.RootOffset, rootWithin)
	}
	r.header = h
	if r.root, err = r.directory(h.RootOffset, h.RootLength); err != nil {
		return nil, fmt.Errorf("pmtiles: root directory: %w", err)
	}
	return r, nil
}

// Header is the archive's header.
func (r *Reader) Header() Header { return r.header }

// Tile reads one tile in XYZ numbering. A tile the archive does not hold
// (or no archive could: a position off the zoom's grid) is an error that
// is fs.ErrNotExist. The context is looked at before the archive is read;
// a read under way is the io.ReaderAt's to finish. The errors do not name
// the tile, which the caller has.
func (r *Reader) Tile(ctx context.Context, z, x, y int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if z < 0 || z > 31 || x < 0 || y < 0 || uint64(x) >= 1<<uint(z) || uint64(y) >= 1<<uint(z) { // in uint64: 1<<31 overflows a 32-bit int
		return nil, errNoTile
	}
	id := TileID(uint8(z), uint32(x), uint32(y))
	dir := r.root
	for range maxDepth {
		e, ok := find(dir, id)
		if !ok {
			return nil, errNoTile
		}
		if e.runLength > 0 {
			at, err := within(r.header.DataOffset, r.header.DataLength, e.offset, uint64(e.length))
			if err != nil {
				return nil, fmt.Errorf("pmtiles: %w", err)
			}
			data, err := r.read(at, uint64(e.length), maxTileRead)
			if err != nil {
				return nil, fmt.Errorf("pmtiles: %w", err)
			}
			return data, nil
		}
		var err error
		if dir, err = r.leaf(e.offset, uint64(e.length)); err != nil {
			return nil, fmt.Errorf("pmtiles: %w", err)
		}
	}
	return nil, fmt.Errorf("pmtiles: directories nested deeper than %d", maxDepth)
}

// errNoTile is the error for a tile the archive does not hold.
var errNoTile = fmt.Errorf("pmtiles: no such tile: %w", fs.ErrNotExist)

// leaf is a leaf directory, read once.
func (r *Reader) leaf(offset, length uint64) ([]entry, error) {
	r.mu.Lock()
	dir, ok := r.leaves[offset]
	r.mu.Unlock()
	if ok {
		return dir, nil
	}
	at, err := within(r.header.LeafOffset, r.header.LeafLength, offset, length)
	if err != nil {
		return nil, fmt.Errorf("leaf directory: %w", err)
	}
	dir, err = r.directory(at, length)
	if err != nil {
		return nil, fmt.Errorf("leaf directory: %w", err)
	}
	r.keep(offset, dir)
	return dir, nil
}

// keep keeps a leaf directory read, within leafCacheSize leaves and
// maxCachedEntries entries; past either, the leaves kept are forgotten (a
// bound, not a policy).
func (r *Reader) keep(offset uint64, dir []entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.leaves[offset]; ok {
		return
	}
	if len(r.leaves) >= leafCacheSize || r.cached+len(dir) > maxCachedEntries {
		clear(r.leaves)
		r.cached = 0
	}
	r.leaves[offset] = dir
	r.cached += len(dir)
}

// directory reads, unpacks and decodes one directory, within
// maxDirectoryBytes packed and unpacked.
func (r *Reader) directory(offset, length uint64) ([]entry, error) {
	if length > maxDirectoryBytes {
		return nil, fmt.Errorf("a directory of %d bytes, more than %d", length, maxDirectoryBytes)
	}
	raw, err := r.read(offset, length, maxDirectoryBytes)
	if err != nil {
		return nil, err
	}
	switch r.header.InternalCompression {
	case CompressionUnknown, CompressionNone:
	case CompressionGzip:
		if raw, err = unzip.Limited(raw, maxDirectoryBytes); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("internal compression %d: only gzip or none is read", r.header.InternalCompression)
	}
	return decodeDirectory(raw)
}

// within is where length bytes at offset into a section of size bytes
// that starts at base are in the archive, or an error for bytes that do
// not end within the section: a damaged entry read the header, the
// metadata or a directory as a tile, or wrapped around past any
// archive's end to bytes from elsewhere.
func within(base, size, offset, length uint64) (uint64, error) {
	end, carry := bits.Add64(offset, length, 0)
	if carry != 0 || end > size {
		return 0, fmt.Errorf("%d bytes at %d in a section of %d", length, offset, size)
	}
	at, carry := bits.Add64(base, offset, 0)
	if carry != 0 {
		return 0, fmt.Errorf("%d bytes at %d in a section at %d", length, offset, base)
	}
	return at, nil
}

// read reads length bytes at offset, at most limit of them. The bytes
// are allocated only once the archive is known to hold them: a length a
// damaged entry claims past the archive's end is refused before anything
// is allocated, and from a source that does not tell its size the bytes
// are read as they come, so they cost what the archive holds, not what
// the entry claims.
func (r *Reader) read(offset, length, limit uint64) ([]byte, error) {
	if length > limit {
		return nil, fmt.Errorf("a read of %d bytes, more than %d", length, limit)
	}
	// io.ReaderAt takes an int64, and a negative offset is one an
	// io.ReaderAt need not expect: refused here, whatever src is.
	if offset > math.MaxInt64-length {
		return nil, fmt.Errorf("a read of %d bytes at %d, past any archive's end", length, offset)
	}
	if r.size >= 0 && offset+length > uint64(r.size) {
		return nil, fmt.Errorf("a read of %d bytes at %d, past the archive's end at %d: %w", length, offset, r.size, io.ErrUnexpectedEOF)
	}
	if r.size < 0 {
		buf, err := io.ReadAll(io.NewSectionReader(r.src, int64(offset), int64(length)))
		if err == nil && uint64(len(buf)) < length {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}
		return buf, nil
	}
	buf := make([]byte, length)
	n, err := r.src.ReadAt(buf, int64(offset))
	if n == len(buf) {
		return buf, nil // io.ReaderAt may answer EOF with the last byte
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return nil, err
}

// sizeOf is the archive's size in bytes when src tells it, as a
// bytes.Reader, strings.Reader, io.SectionReader or os.File does; -1
// otherwise.
func sizeOf(src io.ReaderAt) int64 {
	switch s := src.(type) {
	case interface{ Size() int64 }:
		return s.Size()
	case interface{ Stat() (fs.FileInfo, error) }:
		if info, err := s.Stat(); err == nil && info.Mode().IsRegular() {
			return info.Size()
		}
	}
	return -1
}

// File is a Reader over an archive on disk.
type File struct {
	*Reader
	f *os.File
}

// Open opens an archive file.
func Open(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r, err := New(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &File{Reader: r, f: f}, nil
}

// Close closes the file.
func (f *File) Close() error { return f.f.Close() }

func parseHeader(b []byte) (Header, error) {
	if len(b) < headerLength || string(b[:7]) != "PMTiles" || b[7] != 3 {
		return Header{}, ErrNotPMTiles
	}
	u := func(at int) uint64 { return binary.LittleEndian.Uint64(b[at:]) }
	deg := func(at int) float64 { return float64(int32(binary.LittleEndian.Uint32(b[at:]))) / 1e7 }
	return Header{
		RootOffset: u(8), RootLength: u(16),
		MetadataOffset: u(24), MetadataLength: u(32),
		LeafOffset: u(40), LeafLength: u(48),
		DataOffset: u(56), DataLength: u(64),
		AddressedTiles: u(72), TileEntries: u(80), TileContents: u(88),
		Clustered:           b[96] == 1,
		InternalCompression: Compression(b[97]),
		TileCompression:     Compression(b[98]),
		TileType:            TileType(b[99]),
		MinZoom:             b[100], MaxZoom: b[101],
		MinLon: deg(102), MinLat: deg(106), MaxLon: deg(110), MaxLat: deg(114),
		CenterZoom: b[118], CenterLon: deg(119), CenterLat: deg(123),
	}, nil
}

// entry is one directory entry: runLength tiles from tileID on share the
// bytes at offset (in the data section), or, with a runLength of 0, a leaf
// directory at offset (in the leaf section).
type entry struct {
	tileID    uint64
	offset    uint64
	length    uint32
	runLength uint32
}

// decodeDirectory reads a directory's entries: their count, then each
// column in turn as varints (tile ids as deltas, run lengths, lengths, and
// offsets plus one, 0 meaning right after the previous entry's bytes).
func decodeDirectory(b []byte) ([]entry, error) {
	r := bytes.NewReader(b)
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("directory: %w", err)
	}
	if n > uint64(len(b))/4 { // every entry takes at least four bytes, one a column
		return nil, fmt.Errorf("directory: %d entries in %d bytes", n, len(b))
	}
	entries := make([]entry, n)
	next := func() uint64 {
		if err != nil {
			return 0
		}
		var v uint64
		v, err = binary.ReadUvarint(r)
		return v
	}
	var id uint64
	for i := range entries {
		id += next()
		entries[i].tileID = id
	}
	for i := range entries {
		entries[i].runLength = uint32(next())
	}
	for i := range entries {
		entries[i].length = uint32(next())
	}
	for i := range entries {
		v := next()
		switch {
		case v > 0:
			entries[i].offset = v - 1
		case i > 0:
			entries[i].offset = entries[i-1].offset + uint64(entries[i-1].length)
		case err == nil: // nothing precedes the first entry
			err = errors.New("the first entry has no offset")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("directory: %w", err)
	}
	return entries, nil
}

// find is the entry for a tile id: the last entry at or before it, when
// it is a leaf directory or its run reaches the id.
func find(entries []entry, id uint64) (entry, bool) {
	i := sort.Search(len(entries), func(i int) bool { return entries[i].tileID > id }) - 1
	if i < 0 {
		return entry{}, false
	}
	e := entries[i]
	if e.runLength == 0 || id-e.tileID < uint64(e.runLength) {
		return e, true
	}
	return entry{}, false
}

// TileID is a tile's position on the archive's Hilbert curve: the tiles of
// every lower zoom first, then the tile's place along the curve at its
// zoom.
func TileID(z uint8, x, y uint32) uint64 {
	var id uint64
	for i := uint8(0); i < z; i++ {
		id += 1 << (2 * i)
	}
	n := uint64(1) << z
	tx, ty := uint64(x), uint64(y)
	for s := n >> 1; s > 0; s >>= 1 {
		var rx, ry uint64
		if tx&s != 0 {
			rx = 1
		}
		if ty&s != 0 {
			ry = 1
		}
		id += s * s * ((3 * rx) ^ ry)
		if ry == 0 { // rotate the quadrant
			if rx == 1 {
				tx, ty = n-1-tx, n-1-ty
			}
			tx, ty = ty, tx
		}
	}
	return id
}
