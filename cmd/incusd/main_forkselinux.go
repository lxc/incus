package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/server/selinux"
)

type cmdForkselinux struct {
	global *cmdGlobal
}

func (c *cmdForkselinux) command() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Use = "forkselinux <context>"
	cmd.Args = cobra.ExactArgs(1)
	cmd.Short = "Label the container /dev"
	cmd.Long = `Description:
  Label the container /dev

  This internal command is used as a mount hook to apply the instance
  SELinux file context to the /dev file system set up by liblxc.
`
	cmd.Hidden = true
	cmd.RunE = c.run

	return cmd
}

func (c *cmdForkselinux) run(_ *cobra.Command, args []string) error {
	rootfs := os.Getenv("LXC_ROOTFS_MOUNT")
	if rootfs == "" {
		return errors.New("No LXC_ROOTFS_MOUNT in environment")
	}

	path := filepath.Join(rootfs, "dev")

	// Only ever label the tmpfs mounted by liblxc.
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}

	if !fi.IsDir() {
		return nil
	}

	var stfs unix.Statfs_t

	err = unix.Statfs(path, &stfs)
	if err != nil {
		return err
	}

	if stfs.Type != unix.TMPFS_MAGIC {
		return nil
	}

	// Don't prevent startup on policies that refuse the relabeling.
	err = selinux.LabelTree(path, args[0], "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to label %q: %v\n", path, err)
	}

	return nil
}
