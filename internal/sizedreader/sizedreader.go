// Package sizedreader converts arbitrary readers into seekable readers with a
// known remaining length, which object storage PUT requests require.
package sizedreader

import (
	"bytes"
	"io"
)

// Resolve returns a seekable reader positioned at the data to upload together
// with its exact remaining length.
//
// Seekable readers are returned unchanged (their current offset is preserved)
// and *bytes.Buffer is drained without copying. Any other reader is buffered
// fully into memory, because S3-compatible services reject uploads that lack
// a Content-Length header. A zero-length result is always an empty
// *bytes.Reader so SDKs that treat ContentLength 0 as "unset" still detect it.
func Resolve(r io.Reader) (io.ReadSeeker, int64, error) {
	if r == nil {
		return bytes.NewReader(nil), 0, nil
	}

	if rs, ok := r.(io.ReadSeeker); ok {
		if n, err := remaining(rs); err == nil {
			if n <= 0 {
				return bytes.NewReader(nil), 0, nil
			}
			return rs, n, nil
		}
	}

	if buf, ok := r.(*bytes.Buffer); ok {
		data := buf.Next(buf.Len())
		return bytes.NewReader(data), int64(len(data)), nil
	}

	data, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, err
	}
	return bytes.NewReader(data), int64(len(data)), nil
}

func remaining(s io.Seeker) (int64, error) {
	cur, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	end, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if _, err = s.Seek(cur, io.SeekStart); err != nil {
		return 0, err
	}
	return end - cur, nil
}
