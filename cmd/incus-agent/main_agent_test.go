package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloudInitOrdered(t *testing.T) {
	tests := []struct {
		name     string
		files    []string
		expected bool
	}{
		{"legacy image", []string{"run/systemd/system/", "run/cloud-init/enabled"}, false},
		{"systemd enabled", []string{"usr/lib/incus/agent-cloud-init-ordered", "run/systemd/system/", "run/cloud-init/enabled"}, true},
		{"systemd disabled", []string{"usr/lib/incus/agent-cloud-init-ordered", "run/systemd/system/", "run/cloud-init/disabled"}, false},
		{"systemd no generator verdict", []string{"usr/lib/incus/agent-cloud-init-ordered", "run/systemd/system/"}, false},
		{"datasource already picked", []string{"usr/lib/incus/agent-cloud-init-ordered", "run/systemd/system/", "run/cloud-init/enabled", "run/cloud-init/instance-data.json"}, false},
		{"openrc", []string{"usr/lib/incus/agent-cloud-init-ordered"}, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, file := range test.files {
				path := filepath.Join(root, file)

				// A trailing slash only creates the directory.
				if strings.HasSuffix(file, "/") {
					err := os.MkdirAll(path, 0o755)
					if err != nil {
						t.Fatal(err)
					}

					continue
				}

				err := os.MkdirAll(filepath.Dir(path), 0o755)
				if err != nil {
					t.Fatal(err)
				}

				err = os.WriteFile(path, nil, 0o644)
				if err != nil {
					t.Fatal(err)
				}
			}

			if cloudInitOrdered(root) != test.expected {
				t.Errorf("cloudInitOrdered() = %v, expected %v", !test.expected, test.expected)
			}
		})
	}
}
