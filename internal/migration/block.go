package migration

import (
	"io"
	"runtime"
	"sync"

	"github.com/pierrec/lz4/v4"
)

// nopWriteCloser wraps a writer whose closing is handled by the caller.
type nopWriteCloser struct {
	io.Writer
}

// Close does nothing.
func (nopWriteCloser) Close() error {
	return nil
}

// NewBlockWriter returns the writer to send a block volume through, which must be closed to complete the stream.
func NewBlockWriter(conn io.Writer, compress bool) (io.WriteCloser, error) {
	if !compress {
		return nopWriteCloser{conn}, nil
	}

	cw := &connWriter{w: conn}
	zw := lz4.NewWriter(cw)
	err := zw.Apply(lz4.BlockSizeOption(lz4.Block4Mb), lz4.ConcurrencyOption(min(4, runtime.NumCPU())))
	if err != nil {
		return nil, err
	}

	// Only expose Write and Close as the lz4 writer's ReadFrom can't be called more than once.
	return &compressWriter{zw: zw, conn: cw}, nil
}

// compressWriter fails writes once the connection failed, as the concurrent lz4 writer only reports that on Close.
type compressWriter struct {
	zw   *lz4.Writer
	conn *connWriter
}

// Write compresses p into the connection.
func (w *compressWriter) Write(p []byte) (int, error) {
	err := w.conn.Err()
	if err != nil {
		// Release the pending blocks, a later Close returns the same error.
		_ = w.zw.Close()

		return 0, err
	}

	return w.zw.Write(p)
}

// Close flushes the remaining data and ends the stream.
func (w *compressWriter) Close() error {
	return w.zw.Close()
}

// connWriter records the first write error of the connection.
type connWriter struct {
	w   io.Writer
	mu  sync.Mutex
	err error
}

// Write writes p to the connection, recording any error.
func (c *connWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if err != nil {
		c.mu.Lock()
		if c.err == nil {
			c.err = err
		}

		c.mu.Unlock()
	}

	return n, err
}

// Err returns the first write error of the connection.
func (c *connWriter) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.err
}

// NewBlockReader returns the reader to receive a block volume from, decompressing the data if needed.
func NewBlockReader(conn io.ReadCloser, compress bool) io.ReadCloser {
	if !compress {
		return conn
	}

	// Checking for a following frame at the end of the stream consumes the connection's end of stream marker.
	return struct {
		io.Reader
		io.Closer
	}{lz4.NewReader(conn), conn}
}
