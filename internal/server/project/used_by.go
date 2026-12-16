package project

import (
	"slices"
	"strings"
)

// DeviceUsedByFragment returns the used-by URL fragment for a device configuration key.
func DeviceUsedByFragment(deviceName string, configKey string) string {
	return "devices/" + deviceName + "/" + configKey
}

// SummarizeUsedBy keeps one entry per object, dropping the fragment of objects referenced more than once.
func SummarizeUsedBy(entries []string) []string {
	order := []string{}
	fragments := map[string][]string{}

	for _, entry := range entries {
		base, fragment, _ := strings.Cut(entry, "#")

		existing, seen := fragments[base]
		if !seen {
			order = append(order, base)
		}

		// Ignore exact duplicates.
		if !slices.Contains(existing, fragment) {
			fragments[base] = append(existing, fragment)
		}
	}

	usedBy := make([]string, 0, len(order))
	for _, base := range order {
		refs := fragments[base]
		if len(refs) == 1 && refs[0] != "" {
			usedBy = append(usedBy, base+"#"+refs[0])
			continue
		}

		usedBy = append(usedBy, base)
	}

	return usedBy
}
