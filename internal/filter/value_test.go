package filter_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/lxc/incus/v7/internal/filter"
	"github.com/lxc/incus/v7/shared/api"
)

func TestDotPrefixMatch(t *testing.T) {
	pass := true
	pass = pass && filter.DotPrefixMatch("s.privileged", "security.privileged")
	pass = pass && filter.DotPrefixMatch("u.blah", "user.blah")

	// Only the namespace may be abbreviated.
	pass = pass && filter.DotPrefixMatch("u.foo.bar", "user.foo.bar")
	pass = pass && !filter.DotPrefixMatch("user.f.bar", "user.foo.bar")
	pass = pass && !filter.DotPrefixMatch("user.bla", "user.blah")
	pass = pass && !filter.DotPrefixMatch("s.priv", "security.privileged")

	// The number of members must be the same.
	pass = pass && filter.DotPrefixMatch("arch", "architecture")
	pass = pass && !filter.DotPrefixMatch("u", "user.blah")
	pass = pass && !filter.DotPrefixMatch("u.blah", "user")
	pass = pass && !filter.DotPrefixMatch("u.blah.blah", "user.blah")
	pass = pass && !filter.DotPrefixMatch("u.b.blah", "user.b.b.blah")

	if !pass {
		t.Error("failed prefix matching")
	}
}

func TestDotPrefixMatch_Allocations(t *testing.T) {
	short := strings.Repeat("a.", 1000) + "a"

	// This runs for every key of an object, so it mustn't split the user provided identifier.
	allocs := testing.AllocsPerRun(10, func() {
		filter.DotPrefixMatch(short, "user.blah")
	})

	assert.Zero(t, allocs)
}

func TestValueOf_ConfigPrefix(t *testing.T) {
	config := map[string]string{
		"user.foo":     "user",
		"ui.foo":       "ui",
		"volatile.foo": "volatile",
		"user.foo.bar": "nested",
	}

	cases := map[string]any{}
	cases["user.foo"] = "user"
	cases["us.foo"] = "user"
	cases["v.foo"] = "volatile"
	cases["u.foo.bar"] = "nested"

	// The first match in sorted order wins.
	cases["u.foo"] = "ui"

	// No match.
	cases["u"] = ""
	cases["u.bar"] = ""
	cases["u.foo.bar.baz"] = ""

	for field := range cases {
		t.Run(field, func(t *testing.T) {
			value := filter.ValueOf(config, field)
			assert.Equal(t, cases[field], value)
		})
	}
}

func TestValueOf_Instance(t *testing.T) {
	date := time.Date(2020, 1, 29, 11, 10, 32, 0, time.UTC)
	instance := api.Instance{
		InstancePut: api.InstancePut{
			Architecture: "x86_64",
			Config: map[string]string{
				"image.os": "BusyBox",
			},
			Stateful: false,
		},
		CreatedAt: date,
		Name:      "c1",
		ExpandedConfig: map[string]string{
			"image.os":  "BusyBox",
			"user.bla":  "abc",
			"user.blah": "def",
		},
		ExpandedDevices: map[string]map[string]string{
			"root": {
				"path": "/",
				"pool": "default",
				"type": "disk",
			},
		},
		Status: "Running",
	}

	cases := map[string]any{}
	cases["architecture"] = "x86_64"
	cases["created_at"] = date
	cases["config.image.os"] = "BusyBox"
	cases["name"] = "c1"
	cases["expanded_config.image.os"] = "BusyBox"
	cases["expanded_config.im.os"] = "BusyBox"
	cases["expanded_config.user.bla"] = "abc"
	cases["expanded_config.user.blah"] = "def"
	cases["expanded_devices.root.pool"] = "default"
	cases["status"] = "Running"
	cases["stateful"] = false

	for field := range cases {
		t.Run(field, func(t *testing.T) {
			value := filter.ValueOf(instance, field)
			assert.Equal(t, cases[field], value)
		})
	}
}
