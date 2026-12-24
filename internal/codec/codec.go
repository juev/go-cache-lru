// Package codec compresses cache objects. The local cache and the remote
// share it, so an object that is already compressed can be uploaded as it
// is.
package codec

import (
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
)

// Method is a compression method. The zero value is None.
type Method string

// Compression methods.
const (
	None Method = ""
	Zstd Method = "zstd"
	LZ4  Method = "lz4"
)

// Parse returns the method with the given name.
func Parse(name string) (Method, error) {
	switch m := Method(name); m {
	case Zstd, LZ4:
		return m, nil
	case "none":
		return None, nil
	}
	return None, fmt.Errorf("unknown compression method %q (known: none, zstd, lz4)", name)
}

// String returns the name that Parse accepts.
func (m Method) String() string {
	if m == None {
		return "none"
	}
	return string(m)
}

// maxWindow bounds the memory a zstd stream can make the decoder use. The
// encoder needs 4 MiB.
const maxWindow = 32 << 20

// Encoders and decoders hold large buffers, so they are reused.
var (
	zstdWriters = sync.Pool{New: func() any {
		// The fastest level saves nearly as much as the default on Go
		// objects: 4.1 against 4.2 times.
		w, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		if err != nil {
			panic(err) // only for invalid options
		}
		return w
	}}
	zstdReaders = sync.Pool{New: func() any {
		r, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow))
		if err != nil {
			panic(err) // only for invalid options
		}
		return r
	}}
	lz4Writers = sync.Pool{New: func() any { return lz4.NewWriter(nil) }}
	lz4Readers = sync.Pool{New: func() any { return lz4.NewReader(nil) }}
)

// Compress copies src to dst in compressed form.
func (m Method) Compress(dst io.Writer, src io.Reader) error {
	var w io.WriteCloser
	switch m {
	case None:
		_, err := io.Copy(dst, src)
		return err
	case Zstd:
		z := zstdWriters.Get().(*zstd.Encoder)
		defer zstdWriters.Put(z)
		z.Reset(dst)
		w = z
	case LZ4:
		z := lz4Writers.Get().(*lz4.Writer)
		defer lz4Writers.Put(z)
		z.Reset(dst)
		w = z
	default:
		return fmt.Errorf("unknown compression method %q", string(m))
	}
	_, err := io.Copy(w, src)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return err
}

// NewReader returns a reader of the data that Compress wrote to src. Close
// it to release its buffers; that does not close src.
func (m Method) NewReader(src io.Reader) (io.ReadCloser, error) {
	switch m {
	case None:
		return io.NopCloser(src), nil
	case Zstd:
		z := zstdReaders.Get().(*zstd.Decoder)
		if err := z.Reset(src); err != nil {
			zstdReaders.Put(z)
			return nil, err
		}
		return &reader{Reader: z, release: func() {
			_ = z.Reset(nil) // drop src
			zstdReaders.Put(z)
		}}, nil
	case LZ4:
		z := lz4Readers.Get().(*lz4.Reader)
		z.Reset(src)
		return &reader{Reader: z, release: func() { lz4Readers.Put(z) }}, nil
	}
	return nil, fmt.Errorf("unknown compression method %q", string(m))
}

// reader returns its decoder to the pool on Close.
type reader struct {
	io.Reader
	release func()
}

func (r *reader) Close() error {
	if r.release != nil {
		r.release()
		r.Reader, r.release = eof{}, nil
	}
	return nil
}

// eof replaces a released reader.
type eof struct{}

func (eof) Read([]byte) (int, error) { return 0, io.EOF }
