package xz

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"runtime"
	"testing"
)

// decodeAll decodes b and returns the error, of the constructor or a read.
func decodeAll(newReader func(io.Reader, Options) (io.Reader, error), b []byte, opts Options) ([]byte, error) {
	r, err := newReader(bytes.NewReader(b), opts)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// TestXZRejectsLargeWindow: a stream declaring a 64 MiB dictionary (xz -9)
// is refused with the default options, however small its output.
func TestXZRejectsLargeWindow(t *testing.T) {
	b, err := os.ReadFile("testdata/text-9e.xz")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeAll(NewReader, b, Options{}); err == nil || len(got) != 0 {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
}

func TestXZMaxWindowOption(t *testing.T) {
	b, err := os.ReadFile("testdata/text-9e.xz")
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeAll(NewReader, b, Options{MaxWindow: 64 << 20})
	if err != nil || !bytes.Equal(got, inputs["text"]) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
}

// TestTruncated: every proper prefix of a stream is an error.
func TestTruncated(t *testing.T) {
	for _, name := range []string{"text-6.xz", "text-blocks.xz", "text-none.xz", "empty.xz"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for i := range b {
			if _, err := decodeAll(NewReader, b[:i], Options{}); err == nil {
				t.Errorf("%s cut to %d of %d bytes: no error", name, i, len(b))
			}
		}
	}
}

// TestPadding: stream padding is groups of 4 zero bytes, after a stream.
func TestPadding(t *testing.T) {
	b, err := os.ReadFile("testdata/text-6.xz")
	if err != nil {
		t.Fatal(err)
	}
	for n := range 13 {
		padded := append(bytes.Clone(b), make([]byte, n)...)
		if _, err := decodeAll(NewReader, padded, Options{}); (err == nil) != (n%4 == 0) {
			t.Errorf("%d bytes of padding: %v", n, err)
		}
	}
	if _, err := decodeAll(NewReader, append(make([]byte, 4), b...), Options{}); err == nil {
		t.Error("padding before the stream: no error")
	}
}

// TestLZMAProperties: lc + lp above 4 is refused, as liblzma does.
func TestLZMAProperties(t *testing.T) {
	b, err := os.ReadFile("testdata/text.lzma")
	if err != nil {
		t.Fatal(err)
	}
	b = bytes.Clone(b)
	b[0] = 4*9 + 1 // lc 1, lp 4
	if _, err := NewLZMAReader(bytes.NewReader(b), Options{}); err == nil {
		t.Error("lc + lp = 5: no error")
	}
	binary.LittleEndian.PutUint64(b[5:], 1<<62)
	b[0] = 93
	if _, err := decodeAll(NewLZMAReader, b, Options{}); err == nil {
		t.Error("a size of 1<<62: no error")
	}
}

// TestBlockHeaderPastTheEnd: a block header size byte that claims more
// than what is left of the input is an error, not the end of the stream
// (ulikunitz/xz reports it as the end, the footer swallowed).
func TestBlockHeaderPastTheEnd(t *testing.T) {
	var out bytes.Buffer
	w := NewStoredWriter(&out)
	w.Write([]byte("a small file, shorter than the largest block header"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stream := out.Bytes()
	for name, prefix := range map[string][]byte{"one stream": nil, "the second stream": stream} {
		b := append(bytes.Clone(prefix), stream...)
		b[len(prefix)+12] = 0xff // the first block header's size: 1 KiB
		if got, err := decodeAll(NewReader, b, Options{}); err == nil {
			t.Errorf("%s: %d bytes, no error", name, len(got))
		}
	}
}

// TestLazyWindow: a stream declaring 64 MiB gets what its output needs,
// not what it declares.
func TestLazyWindow(t *testing.T) {
	b, err := os.ReadFile("testdata/text-9e.xz")
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := decodeAll(NewReader, b, Options{MaxWindow: 64 << 20}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("%d bytes allocated", n)
	}
}

// TestLZMAEmptyWithoutMarker: a declared size of 0 needs the end marker.
func TestLZMAEmptyWithoutMarker(t *testing.T) {
	b := []byte{0x5d, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // 64 KiB dictionary, size 0, the range coder's start
	if _, err := decodeAll(NewLZMAReader, b, Options{}); err == nil {
		t.Error("no error")
	}
}
