package zstd

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"testing"
	"testing/iotest"
)

// TestZstdRejectsLargeWindow: a frame declaring a window above the limit
// is refused, however small its output: by its window descriptor, or, a
// single segment, by its content size.
func TestZstdRejectsLargeWindow(t *testing.T) {
	// one empty raw block, the last
	described := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x70, 0x01, 0x00, 0x00}                // 16 MiB
	single := []byte{0x28, 0xb5, 0x2f, 0xfd, 0xa0, 0x01, 0x00, 0x80, 0x00, 0x01, 0x00, 0x00} // 8 MiB + 1
	for name, b := range map[string][]byte{"window descriptor": described, "single segment": single, "a later frame": append(bytes.Clone(fixture(t, "empty.zst")), described...)} {
		if _, err := decode(b, Options{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := decode(described, Options{MaxWindow: 16 << 20}); err != nil {
		t.Errorf("within the limit: %v", err)
	}
}

// TestTruncatedFrame: a prefix of a frame, and a stray byte or a partial
// skippable frame after one, are errors.
func TestTruncatedFrame(t *testing.T) {
	b := fixture(t, "text-3.zst")
	for i := range b {
		if _, err := decode(b[:i], Options{}); err == nil {
			t.Errorf("cut to %d of %d bytes: no error", i, len(b))
		}
	}
	skip := []byte{0x50, 0x2a, 0x4d, 0x18, 0x03, 0x00, 0x00, 0x00, 1, 2, 3}
	whole := append(bytes.Clone(b), skip...)
	for i := len(b) + 1; i < len(whole); i++ {
		if _, err := decode(whole[:i], Options{}); err == nil {
			t.Errorf("cut to %d, %d bytes into a skippable frame: no error", i, i-len(b))
		}
	}
}

// TestAbandonedReaders: a reader that is not read to the end, or never,
// leaves no goroutine behind.
func TestAbandonedReaders(t *testing.T) {
	b := fixture(t, "log-19.zst")
	before := runtime.NumGoroutine()
	for range 100 {
		r, err := NewReader(bytes.NewReader(b), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Read(make([]byte, 10)); err != nil {
			t.Fatal(err)
		}
		if _, err := NewReader(bytes.NewReader(b), Options{}); err != nil {
			t.Fatal(err)
		}
	}
	if after := runtime.NumGoroutine(); after > before+5 {
		t.Errorf("%d goroutines, %d before", after, before)
	}
}

// TestReaderKeepsItsEnd: after the end or an error, when the decoder is
// closed, Read returns the same again.
func TestReaderKeepsItsEnd(t *testing.T) {
	text := fixture(t, "text-3.zst")
	for _, b := range [][]byte{text, text[:len(text)-1]} {
		r, err := NewReader(bytes.NewReader(b), Options{})
		if err != nil {
			t.Fatal(err)
		}
		_, first := io.Copy(io.Discard, r)
		if first == nil {
			first = io.EOF
		}
		if n, err := r.Read(make([]byte, 10)); n != 0 || err != first {
			t.Errorf("after %v: %d, %v", first, n, err)
		}
	}
}

// TestHugeContentSize: a content size of all ones, which the library takes
// for no content size, is refused in the first frame.
func TestHugeContentSize(t *testing.T) {
	// a 1 KiB window, an 8-byte content size, one raw block holding "a"
	b := []byte{0x28, 0xb5, 0x2f, 0xfd, 0xc0, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x09, 0x00, 0x00, 'a'}
	if got, err := decode(b, Options{}); err == nil {
		t.Errorf("%q, no error", got)
	}
}

// TestReadErrorFirst: an error reading the header is the one returned.
func TestReadErrorFirst(t *testing.T) {
	broken := errors.New("disk on fire")
	if _, err := NewReader(iotest.ErrReader(broken), Options{}); !errors.Is(err, broken) {
		t.Errorf("%v", err)
	}
}
