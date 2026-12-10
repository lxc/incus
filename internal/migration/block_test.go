package migration

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// failingConn accepts a few writes, then fails like a dropped connection.
type failingConn struct {
	bytes.Buffer
	writes int
}

// Write records p until the connection fails.
func (c *failingConn) Write(p []byte) (int, error) {
	if c.writes == 0 {
		return 0, errors.New("Connection lost")
	}

	c.writes--

	return c.Buffer.Write(p)
}

// zeroReader returns size bytes of zeroes, like an empty disk.
type zeroReader struct {
	size int64
}

// Read fills p with zeroes until size is used up.
func (r *zeroReader) Read(p []byte) (int, error) {
	if r.size == 0 {
		return 0, io.EOF
	}

	n := min(int64(len(p)), r.size)
	clear(p[:n])
	r.size -= n

	return int(n), nil
}

func TestBlockWriterConnectionFailure(t *testing.T) {
	const size = 1 << 40

	conn := &failingConn{writes: 3}

	w, err := NewBlockWriter(conn, true)
	if err != nil {
		t.Fatal(err)
	}

	// Hide ReadFrom so the copy goes through Write, as util.SafeCopy does.
	src := &zeroReader{size: size}
	_, err = io.Copy(struct{ io.Writer }{w}, src)
	if err == nil {
		t.Fatal("Copy succeeded despite the connection failure")
	}

	read := size - src.size
	if read > 256<<20 {
		t.Fatalf("Read %d bytes before noticing the connection failure", read)
	}

	err = w.Close()
	if err == nil {
		t.Fatal("Close succeeded despite the connection failure")
	}

	// The target mustn't take what got through for a complete stream.
	_, err = io.Copy(io.Discard, NewBlockReader(io.NopCloser(&conn.Buffer), true))
	if err == nil {
		t.Fatal("Truncated stream decoded without an error")
	}
}
