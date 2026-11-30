package main

/*
#include <linux/fs.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/shared/logger"
)

type cmdForkfreeze struct {
	global *cmdGlobal
}

func (c *cmdForkfreeze) command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forkfreeze <path>"
	cmd.Short = "Freeze a filesystem until released"
	cmd.Long = `Description:
  Freeze a filesystem until released

  This internal command freezes the filesystem at the provided path and
  writes a byte to its standard output once frozen. The filesystem is
  thawed when standard input is closed, when no byte was received on it
  for 5 seconds or after 5 minutes.
`
	cmd.RunE = c.run
	cmd.Hidden = true

	return cmd
}

func (c *cmdForkfreeze) run(cmd *cobra.Command, args []string) error {
	// Quick checks.
	if len(args) != 1 {
		_ = cmd.Help()

		if len(args) == 0 {
			return nil
		}

		return errors.New("Missing required arguments")
	}

	// Only root should run this
	if os.Geteuid() != 0 {
		return errors.New("This must be run as root")
	}

	// Hold the filesystem open so thawing doesn't need a path lookup.
	dir, err := os.Open(args[0])
	if err != nil {
		return err
	}

	defer logger.WarnOnError(dir.Close, "Failed to close directory")

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, unix.SIGHUP, unix.SIGINT, unix.SIGTERM)

	err = unix.IoctlSetInt(int(dir.Fd()), uint(C.FIFREEZE), 0)
	if err != nil {
		return fmt.Errorf("Failed freezing filesystem: %w", err)
	}

	// Tell the parent that the filesystem is frozen.
	_, err = os.Stdout.Write([]byte{0})

	// Relay the heartbeats from the parent.
	heartbeat := make(chan struct{})
	go func() {
		buf := make([]byte, 1)

		for {
			_, err := os.Stdin.Read(buf)
			if err != nil {
				close(heartbeat)
				return
			}

			heartbeat <- struct{}{}
		}
	}()

	limit := time.After(5 * time.Minute)
	released := false

	for err == nil && !released {
		select {
		case _, ok := <-heartbeat:
			released = !ok
		case <-time.After(5 * time.Second):
			err = errors.New("Filesystem thawed after losing contact with the daemon")
		case <-limit:
			err = errors.New("Filesystem thawed after reaching the maximum freeze duration")
		case sig := <-signals:
			err = fmt.Errorf("Filesystem thawed after receiving signal %q", sig)
		}
	}

	thawErr := unix.IoctlSetInt(int(dir.Fd()), uint(C.FITHAW), 0)
	if thawErr != nil {
		return fmt.Errorf("Failed thawing filesystem: %w", thawErr)
	}

	return err
}
