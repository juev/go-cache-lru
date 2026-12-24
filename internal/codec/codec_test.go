package codec

import (
	"bytes"
	"io"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	for _, m := range []Method{None, Zstd, LZ4} {
		got, err := Parse(m.String())
		if err != nil || got != m {
			t.Fatalf("Parse(%q) = %q, %v", m.String(), got, err)
		}
		for _, n := range []int{0, 1, 100, 3 << 20} {
			body := bytes.Repeat([]byte("0123456789"), n/10+1)[:n]
			var buf bytes.Buffer
			if err := m.Compress(&buf, bytes.NewReader(body)); err != nil {
				t.Fatal(err)
			}
			if m != None && n > 1000 && buf.Len() > n/10 {
				t.Errorf("%s: %d bytes compressed to %d", m, n, buf.Len())
			}
			// Twice, because readers and writers are reused.
			for range 2 {
				r, err := m.NewReader(bytes.NewReader(buf.Bytes()))
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(r)
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("%s: read %d of %d bytes: %v", m, len(got), n, err)
				}
				if err := r.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if _, err := Parse("gzip"); err == nil {
		t.Error("unknown method: want error")
	}
}

func TestDetectsDamage(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789"), 10000)
	for _, m := range []Method{Zstd, LZ4} {
		var buf bytes.Buffer
		if err := m.Compress(&buf, bytes.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		r, err := m.NewReader(bytes.NewReader(buf.Bytes()[:buf.Len()/2]))
		if err == nil {
			_, err = io.ReadAll(r)
			_ = r.Close()
		}
		if err == nil {
			t.Errorf("%s: truncated data read without error", m)
		}
	}
}
