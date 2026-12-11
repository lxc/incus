package main

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

var errRedirectBlocked = fmt.Errorf("redirect blocked by test policy")

// testTarHeader returns the first 263 bytes of a valid uncompressed tar archive.
func testTarHeader(t *testing.T) []byte {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "index.yaml",
		Mode: 0o644,
		Size: 2,
	}))

	_, err := tw.Write([]byte("{}"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	data := buf.Bytes()
	require.GreaterOrEqual(t, len(data), 263)

	return data[:263]
}

// testISOHeader returns bytes that look like an ISO-9660 volume, which is not a
// volume backup and must be rejected.
func testISOHeader() []byte {
	header := make([]byte, 263)
	copy(header, "\x00")
	return header
}

func probeTestServer(t *testing.T, body []byte, honourRange bool) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if honourRange {
			// A well-behaved server answers a range request with 206.
			rangeHeader := r.Header.Get("Range")
			require.Contains(t, rangeHeader, "bytes=0-")

			w.Header().Set("Content-Range", "bytes 0-262/"+strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)

			return
		}

		// A server that ignores Range streams the whole body with 200.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
}

func TestProbeVolumeBackupSource(t *testing.T) {
	tarHeader := testTarHeader(t)
	isoHeader := testISOHeader()

	t.Run("tar backup with range support", func(t *testing.T) {
		srv := probeTestServer(t, tarHeader, true)
		defer srv.Close()

		err := probeVolumeBackupSource(context.Background(), http.DefaultClient, srv.URL)
		require.NoError(t, err)
	})

	t.Run("tar backup without range support", func(t *testing.T) {
		srv := probeTestServer(t, tarHeader, false)
		defer srv.Close()

		err := probeVolumeBackupSource(context.Background(), http.DefaultClient, srv.URL)
		require.NoError(t, err)
	})

	t.Run("not a backup", func(t *testing.T) {
		srv := probeTestServer(t, isoHeader, true)
		defer srv.Close()

		err := probeVolumeBackupSource(context.Background(), http.DefaultClient, srv.URL)
		require.Error(t, err)
		require.Contains(t, err.Error(), "is not a volume backup")
	})

	t.Run("http error status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()

		err := probeVolumeBackupSource(context.Background(), http.DefaultClient, srv.URL)
		require.Error(t, err)
		require.Contains(t, err.Error(), "Unable to fetch")
	})

	t.Run("redirects go through the client policy", func(t *testing.T) {
		target := probeTestServer(t, tarHeader, true)
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redirector.Close()

		client := &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return errRedirectBlocked
			},
		}

		err := probeVolumeBackupSource(context.Background(), client, redirector.URL)
		require.ErrorIs(t, err, errRedirectBlocked)
	})
}
