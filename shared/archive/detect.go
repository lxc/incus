package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"

	"github.com/lxc/incus/v7/shared/logger"
)

// xzMemoryLimit caps the decompression memory, the file decides the dictionary size.
const xzMemoryLimit = "--memlimit-decompress=512MiB"

// DetectCompression detects compression from a file name.
func DetectCompression(fname string) ([]string, string, []string, error) {
	f, err := os.Open(fname)
	if err != nil {
		return nil, "", nil, err
	}

	defer logger.WarnOnError(f.Close, "Failed to close file")

	return DetectCompressionFile(f)
}

// DetectCompressionFile detects the compression type of a file and returns the tar arguments needed
// to unpack the file, compression type (in the form of a file extension), and the command needed
// to decompress the file to an uncompressed tarball.
func DetectCompressionFile(f io.Reader) ([]string, string, []string, error) {
	// read header parts to detect compression method
	// bz2 - 2 bytes, 'BZ' signature/magic number
	// gz - 2 bytes, 0x1f 0x8b
	// lzma - 6 bytes, { [0x000, 0xE0], '7', 'z', 'X', 'Z', 0x00 } -
	// xz - 6 bytes,  header format { 0xFD, '7', 'z', 'X', 'Z', 0x00 }
	// tar - 263 bytes, trying to get ustar from 257 - 262
	// lz4 - 4 bytes 0x04 0x22 0x4d 0x18, magic number
	header := make([]byte, 263)
	n, err := f.Read(header)
	if err != nil {
		return nil, "", nil, err
	}

	// pzstd writes a skippable frame ahead of the zstd data, look past it.
	zstdMagic := []byte{0x28, 0xb5, 0x2f, 0xfd}
	isZstd := n >= 4 && bytes.Equal(header[0:4], zstdMagic)
	if !isZstd && n >= 12 && header[0]&0xf0 == 0x50 && bytes.Equal(header[1:4], []byte{0x2a, 0x4d, 0x18}) {
		size := binary.LittleEndian.Uint32(header[4:8])
		isZstd = size <= uint32(n-12) && bytes.Equal(header[8+size:12+size], zstdMagic)
	}

	switch {
	// Compressed tar handling.
	case n >= 2 && bytes.Equal(header[0:2], []byte{'B', 'Z'}):
		return []string{"-jxf"}, ".tar.bz2", []string{"bzip2", "-d"}, nil
	case n >= 2 && bytes.Equal(header[0:2], []byte{0x1f, 0x8b}):
		// Prefer pigz when available.
		_, err := exec.LookPath("pigz")
		if err == nil {
			return []string{"-Ipigz", "-xf"}, ".tar.gz", []string{"pigz", "-d", "-p", strconv.Itoa(CompressionThreads())}, nil
		}

		return []string{"-zxf"}, ".tar.gz", []string{"gzip", "-d"}, nil
	case n >= 5 && (bytes.Equal(header[1:5], []byte{'7', 'z', 'X', 'Z'}) && header[0] == 0xFD):
		return []string{"-I", "xz " + xzMemoryLimit, "-xf"}, ".tar.xz", []string{"xz", xzMemoryLimit, "-d"}, nil
	case n >= 5 && (bytes.Equal(header[1:5], []byte{'7', 'z', 'X', 'Z'}) && header[0] != 0xFD):
		return []string{"-I", "lzma " + xzMemoryLimit, "-xf"}, ".tar.lzma", []string{"lzma", xzMemoryLimit, "-d"}, nil
	case n >= 3 && bytes.Equal(header[0:3], []byte{0x5d, 0x00, 0x00}):
		return []string{"-I", "lzma " + xzMemoryLimit, "-xf"}, ".tar.lzma", []string{"lzma", xzMemoryLimit, "-d"}, nil
	case isZstd:
		return []string{"--zstd", "-xf"}, ".tar.zst", []string{"zstd", "-d"}, nil
	case n >= 4 && bytes.Equal(header[0:4], []byte{0x04, 0x22, 0x4d, 0x18}):
		return []string{"-Ilz4", "-xf"}, ".tar.lz4", []string{"lz4", "-d"}, nil

	// Uncompressed tar handling.
	case n >= 262 && bytes.Equal(header[257:262], []byte{'u', 's', 't', 'a', 'r'}):
		return []string{"-xf"}, ".tar", []string{}, nil

	// Other formats.
	case n >= 4 && bytes.Equal(header[0:4], []byte{'h', 's', 'q', 's'}):
		return []string{"-xf"}, ".squashfs", []string{"sqfs2tar", "--no-skip"}, nil
	case n >= 3 && bytes.Equal(header[0:3], []byte{'Q', 'F', 'I'}):
		return []string{""}, ".qcow2", []string{"qemu-img", "convert", "-O", "raw"}, nil
	case n >= 4 && bytes.Equal(header[0:4], []byte{'K', 'D', 'M', 'V'}):
		return []string{""}, ".vmdk", []string{"qemu-img", "convert", "-O", "raw"}, nil
	default:
		return nil, "", nil, errors.New("Unsupported compression")
	}
}
