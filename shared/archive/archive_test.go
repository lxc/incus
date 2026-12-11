package archive

import (
	"testing"
)

func TestUnsquashfsVersionHasXattrsInclude(t *testing.T) {
	tests := map[string]bool{
		"unsquashfs version 4.6.1 (2023/03/25)": true,
		"unsquashfs version 4.7 (2025/06/01)":   true,
		"unsquashfs version 5.0 (2030/01/01)":   true,
		"unsquashfs version 4.5.1 (2022/03/17)": false,
		"unsquashfs: command not found":         false,
		"":                                      false,
	}

	for output, want := range tests {
		got := unsquashfsVersionHasXattrsInclude(output)
		if got != want {
			t.Errorf("unsquashfsVersionHasXattrsInclude(%q) = %v, want %v", output, got, want)
		}
	}
}
