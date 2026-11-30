package unzip

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func gzipped(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

// TestLimitedRefusesMoreThanTheLimit: what unpacks to more than the limit
// is refused for its size, not cut at the limit and then refused for
// whatever the cut made of it.
func TestLimitedRefusesMoreThanTheLimit(t *testing.T) {
	packed := gzipped(make([]byte, 100))
	if got, err := Limited(packed, 100); err != nil || len(got) != 100 {
		t.Fatalf("100 bytes under a limit of 100 = %d bytes, %v", len(got), err)
	}
	if got, err := Limited(packed, 99); err == nil || !strings.Contains(err.Error(), "more than 99 bytes") {
		t.Fatalf("100 bytes under a limit of 99 = %d bytes, %v; want refused for its size", len(got), err)
	}
	if _, err := Limited([]byte("not gzip"), 100); err == nil {
		t.Fatal("bytes that are not gzip were unpacked")
	}
}

func TestGzippedReadsTheMagicNumber(t *testing.T) {
	if !Gzipped(gzipped([]byte("x"))) {
		t.Error("gzip is not gzipped")
	}
	for _, b := range [][]byte{nil, {0x1f}, {0x1f, 0x8b}, []byte("plain")} {
		if Gzipped(b) {
			t.Errorf("%q is gzipped", b)
		}
	}
}

// TestLimitedReusesItsReaders: a gzip reader's inflater, some 40 KB, was
// made for every tile. The readers are pooled, unpack what each caller
// gives them from many goroutines at once, and keep no caller's bytes.
func TestLimitedReusesItsReaders(t *testing.T) {
	inputs := make([][]byte, 16)
	for i := range inputs {
		inputs[i] = []byte(strings.Repeat(fmt.Sprintf("tile %d ", i), 100+i))
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for k := range 200 {
				i := (g + k) % len(inputs)
				got, err := Limited(gzipped(inputs[i]), 1<<20)
				if err != nil || !bytes.Equal(got, inputs[i]) {
					t.Errorf("input %d came back as %d bytes, %v", i, len(got), err)
					return
				}
			}
		})
	}
	wg.Wait()

	packed := gzipped(inputs[0])
	if _, err := Limited(packed, 1<<20); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const n = 100
	for range n {
		if _, err := Limited(packed, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / n; per > 16<<10 {
		t.Errorf("unpacking %d bytes allocated %d bytes a time", len(inputs[0]), per)
	}
	r := readers.Get().(*reader)
	if r.src.Len() != 0 || r.src.Size() != 0 {
		t.Errorf("a pooled reader keeps %d bytes of a caller's", r.src.Size())
	}
	readers.Put(r)
}
