package server

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/juev/go-cache-lru/internal/codec"
)

// A remote object is a header line followed by the body:
//
//	gclru2 <output ID in hex> <size of the uncompressed body> <method>\n
//
// The header makes an object readable whatever the settings of the reader,
// and drivers need to store nothing but bytes.
const remoteMagic = "gclru2"

// remotePrefix separates the format from earlier ones in the same storage.
const remotePrefix = "v2/"

// remoteKey returns the storage key of an action.
func remoteKey(action []byte) string {
	a := hex.EncodeToString(action)
	return remotePrefix + a[:2] + "/" + a
}

// remoteHeader returns the first line of a remote object.
func remoteHeader(output []byte, size int64, m codec.Method) []byte {
	return fmt.Appendf(nil, "%s %x %d %s\n", remoteMagic, output, size, m)
}

var errRemoteHeader = errors.New("malformed remote object")

// remoteObject is a decoded remote object.
type remoteObject struct {
	output []byte
	size   int64
	body   io.ReadCloser // uncompressed
}

// decodeRemote reads the header from r and returns the object, whose body
// continues to read from r.
func decodeRemote(r io.Reader) (*remoteObject, error) {
	br := bufio.NewReader(r)
	line, err := br.ReadSlice('\n') // fails for lines longer than the buffer
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRemoteHeader, err)
	}
	f := strings.Fields(string(bytes.TrimSpace(line)))
	if len(f) != 4 || f[0] != remoteMagic {
		return nil, errRemoteHeader
	}
	var o remoteObject
	if o.output, err = hex.DecodeString(f[1]); err != nil {
		return nil, fmt.Errorf("%w: %w", errRemoteHeader, err)
	}
	if o.size, err = strconv.ParseInt(f[2], 10, 64); err != nil {
		return nil, fmt.Errorf("%w: %w", errRemoteHeader, err)
	}
	m, err := codec.Parse(f[3])
	if err != nil {
		return nil, err
	}
	o.body, err = m.NewReader(br)
	return &o, err
}
