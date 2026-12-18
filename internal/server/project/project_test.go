package project_test

import (
	"fmt"

	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/shared/api"
)

func ExampleInstance() {
	prefixed := project.Instance(api.ProjectDefaultName, "test")
	fmt.Println(prefixed)

	prefixed = project.Instance("project_name", "test1")
	fmt.Println(prefixed)
	// Output: test
	// project_name_test1
}

func ExampleInstanceDevice() {
	name := project.InstanceDevice(api.ProjectDefaultName, "c1", "my_eth0")
	fmt.Println(name)

	name = project.InstanceDevice("foo.bar", "c1", "eth0")
	fmt.Println(name)

	name = project.InstanceDevice(api.ProjectDefaultName, "foo", "bar_c1.eth0")
	fmt.Println(name)
	// Output: c1.my_eth0
	// foo.bar_c1.eth0
	// default_foo.bar_c1.eth0
}

func ExampleInstanceParts() {
	projectName, name := project.InstanceParts("unprefixed")
	fmt.Println(projectName, name)

	projectName, name = project.InstanceParts(project.Instance(api.ProjectDefaultName, "test"))
	fmt.Println(projectName, name)

	projectName, name = project.InstanceParts("project_name_test")
	fmt.Println(projectName, name)

	projectName, name = project.InstanceParts(project.Instance("proj", "test1"))
	fmt.Println(projectName, name)

	// Output: default unprefixed
	// default test
	// project_name test
	// proj test1
}

func ExampleStorageVolume() {
	prefixed := project.StorageVolume(api.ProjectDefaultName, "test")
	fmt.Println(prefixed)

	prefixed = project.StorageVolume("project_name", "test1")
	fmt.Println(prefixed)
	// Output: default_test
	// project_name_test1
}

func ExampleNetworkAllowed() {
	config := map[string]string{
		"features.networks":          "true",
		"restricted":                 "true",
		"restricted.networks.access": "allowed0",
	}

	// The default project always has features.networks enabled but is still filtered.
	p := &api.Project{Name: api.ProjectDefaultName, ProjectPut: api.ProjectPut{Config: config}}
	fmt.Println(project.NetworkAllowed(p, "allowed0", true), project.NetworkAllowed(p, "other0", true))

	// Other projects with features.networks enabled only see their own or shared networks.
	p = &api.Project{Name: "project_name", ProjectPut: api.ProjectPut{Config: config}}
	fmt.Println(project.NetworkAllowed(p, "allowed0", true), project.NetworkAllowed(p, "other0", true))

	// Output: true false
	// true true
}
