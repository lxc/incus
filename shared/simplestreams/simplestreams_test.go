package simplestreams

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestParseStreamInvalidCache checks that empty or invalid JSON cache files are downloaded again instead of being used.
func TestParseStreamInvalidCache(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"empty", ""},
		{"truncated", `{"format":"index:1.0","ind`},
		{"not JSON", "<html>captive portal</html>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"format":"index:1.0","index":{}}`))
			}))

			defer srv.Close()

			cacheDir := t.TempDir()
			cacheFile := filepath.Join(cacheDir, "index.json")
			require.NoError(t, os.WriteFile(cacheFile, []byte(tt.content), 0o644))

			client := NewClient(srv.URL, *srv.Client(), "")
			client.SetCache(cacheDir, time.Hour)

			stream, err := client.parseStream()
			require.NoError(t, err)
			require.Equal(t, "index:1.0", stream.Format)

			cached, err := os.ReadFile(cacheFile)
			require.NoError(t, err)
			require.JSONEq(t, `{"format":"index:1.0","index":{}}`, string(cached))
		})
	}
}
