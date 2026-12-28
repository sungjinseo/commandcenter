package xz

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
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
// than what is left of the input is an error, not the end of the stream.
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

// TestCutWithFooter: a stream cut anywhere, its own footer appended, is an
// error or the whole data: the block check, the index and the footer are all
// read before the end.
func TestCutWithFooter(t *testing.T) {
	files, err := filepath.Glob("testdata/*.xz")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		opts := Options{MaxWindow: 64 << 20}
		want, wantErr := decodeAll(NewReader, b, opts)
		for i := range b {
			cut := append(bytes.Clone(b[:i]), b[len(b)-12:]...)
			got, err := decodeAll(NewReader, cut, opts)
			if err == nil && (wantErr != nil || !bytes.Equal(got, want)) {
				t.Errorf("%s cut to %d bytes and the footer: %d bytes, no error", name, i, len(got))
			}
		}
	}
}

// TestManyBlocks: memory does not grow with the number of blocks.
func TestManyBlocks(t *testing.T) {
	var one bytes.Buffer
	w := NewStoredWriter(&one)
	w.Write([]byte{'x'})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// A stream of blocks copies of that stream's block: its header, its
	// data and their CRC64, then the index of them all.
	const blocks = 1 << 14
	s := one.Bytes()
	block := s[12 : 12+12+8+8] // header; chunk, end and padding; CRC64
	index := binary.AppendUvarint([]byte{0}, blocks)
	for range blocks {
		index = binary.AppendUvarint(binary.AppendUvarint(index, 12+5+8), 1)
	}
	index = append(index, make([]byte, (4-len(index)%4)%4)...)
	index = binary.LittleEndian.AppendUint32(index, crc32.ChecksumIEEE(index))
	footer := append(binary.LittleEndian.AppendUint32(nil, uint32(len(index)/4-1)), 0, checkCRC64)
	b := append(bytes.Clone(s[:12]), bytes.Repeat(block, blocks)...)
	b = append(b, index...)
	b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(footer))
	b = append(append(b, footer...), 'Y', 'Z')

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r, err := NewReader(bytes.NewReader(b), Options{})
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, r)
	runtime.ReadMemStats(&after)
	if err != nil || n != blocks {
		t.Fatalf("%d bytes, %v", n, err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > blocks*512 {
		t.Errorf("%d bytes allocated for %d blocks", got, blocks)
	}
}
