package sizedreader

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

type plainReader struct{ r io.Reader }

func (p plainReader) Read(b []byte) (int, error) { return p.r.Read(b) }

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestResolve(t *testing.T) {
	seeker := strings.NewReader("0123456789")
	if _, err := seeker.Seek(4, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		in       io.Reader
		want     string
		sameType bool
	}{
		{"nil", nil, "", false},
		{"seeker keeps offset", seeker, "456789", true},
		{"empty section reader", io.NewSectionReader(strings.NewReader("abc"), 3, 0), "", false},
		{"bytes buffer", bytes.NewBufferString("buffered"), "buffered", false},
		{"non seekable", plainReader{strings.NewReader("stream-payload")}, "stream-payload", false},
		{"empty non seekable", plainReader{strings.NewReader("")}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, n, err := Resolve(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if n != int64(len(tc.want)) {
				t.Fatalf("length = %d, want %d", n, len(tc.want))
			}
			if tc.sameType && got != tc.in {
				t.Fatal("seekable reader should be returned unchanged")
			}
			if n == 0 {
				if _, ok := got.(*bytes.Reader); !ok {
					t.Fatalf("empty result type = %T, want *bytes.Reader", got)
				}
			}
			data, err := io.ReadAll(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Fatalf("data = %q, want %q", data, tc.want)
			}
		})
	}
}

func TestResolveReadError(t *testing.T) {
	if _, _, err := Resolve(failingReader{}); err == nil {
		t.Fatal("expected read error")
	}
}
