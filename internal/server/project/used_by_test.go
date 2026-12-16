package project_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lxc/incus/v7/internal/server/project"
)

func TestSummarizeUsedBy(t *testing.T) {
	entries := []string{
		"/1.0/profiles/default#devices/eth0/network",
		"/1.0/instances/c1#devices/eth0/network",
		"/1.0/profiles/default#devices/eth1/network",
		"/1.0/instances/c1?project=p1#devices/eth0/network",
		"/1.0/networks/n1",
		"/1.0/networks/n1#network",
	}

	expected := []string{
		"/1.0/profiles/default",
		"/1.0/instances/c1#devices/eth0/network",
		"/1.0/instances/c1?project=p1#devices/eth0/network",
		"/1.0/networks/n1",
	}

	assert.Equal(t, expected, project.SummarizeUsedBy(entries))
}
