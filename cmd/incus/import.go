package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/cmd/incus/color"
	u "github.com/lxc/incus/v7/cmd/incus/usage"
	"github.com/lxc/incus/v7/internal/i18n"
	cli "github.com/lxc/incus/v7/shared/cmd"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/units"
)

type cmdImport struct {
	global *cmdGlobal

	flagStorage string
	flagConfig  []string
	flagDevice  []string
	flagCopy    bool
}

var cmdImportUsage = u.Usage{u.RemoteColonOpt, u.BackupFile, u.NewName(u.Instance).Optional()}

func (c *cmdImport) command() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Use = cli.U("import", cmdImportUsage...)
	cmd.Short = i18n.G("Import instance backups")
	cmd.Long = cli.FormatSection(color.DescriptionPrefix, i18n.G(
		`Import backups of instances including their snapshots.`,
	))
	cmd.Example = cli.FormatSection("", i18n.G(
		`incus import backup0.tar.gz
    Create a new instance using backup0.tar.gz as the source.

incus import backup0.tar.gz u2
    Create a new instance named u2 using backup0.tar.gz as the source.

incus import backup0.tar.gz -s pool1
    Create a new instance on the pool1 storage pool.

incus import backup0.tar.gz -d eth0,ipv4.address=10.0.0.10 -d eth0,ipv6.address=fd42::10
    Create a new instance, overriding the static addresses of its eth0 device to match the local network.

incus import backup0.tar.gz -c boot.autostart=true
    Create a new instance, overriding one of its configuration keys.

incus import backup0.tar.gz u3 --copy
    Create a new instance named u3 with a new identity, alongside the instance the backup was made from.`,
	))

	cmd.RunE = c.run
	cli.AddStringFlag(cmd.Flags(), &c.flagStorage, "storage|s", "", "", i18n.G("Storage pool name"))
	cli.AddStringArrayFlag(cmd.Flags(), &c.flagConfig, "config|c", i18n.G("Config key/value to apply to the new instance (may be passed multiple times)"))
	cli.AddStringArrayFlag(cmd.Flags(), &c.flagDevice, "device|d", i18n.G("New key/value to apply to a specific device (may be passed multiple times)"))
	cli.AddBoolFlag(cmd.Flags(), &c.flagCopy, "copy", i18n.G("Import as a copy, resetting volatile keys like volatile.uuid and MAC addresses"))

	return cmd
}

func (c *cmdImport) run(cmd *cobra.Command, args []string) error {
	parsed, err := c.global.Parse(cmdImportUsage, cmd, args)
	if err != nil {
		return err
	}

	d := parsed[0].RemoteServer
	backupFile := parsed[1].String
	instanceName := parsed[2].String

	var file *os.File
	usePercentage := true
	if isStdin(backupFile) {
		file = os.Stdin
		usePercentage = false
	} else {
		file, err = os.Open(backupFile)
		if err != nil {
			return err
		}

		// The HTTP transport closes the request body, so only warn on unexpected errors.
		defer logger.WarnOnErrorExcept(file.Close, []error{os.ErrClosed}, "Failed to close file")
	}

	fstat, err := file.Stat()
	if err != nil {
		return err
	}

	progress := cli.ProgressRenderer{
		Format: i18n.G("Importing instance: %s"),
		Quiet:  c.global.flagQuiet,
	}

	createArgs := incus.InstanceBackupArgs{
		BackupFile: &ioprogress.ProgressReader{
			ReadCloser: file,
			Tracker: &ioprogress.ProgressTracker{
				Length: fstat.Size(),
				Handler: func(v int64, speed int64) {
					if usePercentage {
						progress.UpdateProgress(ioprogress.ProgressData{Text: fmt.Sprintf("%d%% (%s/s)", v, units.GetByteSizeString(speed, 2))})
					} else {
						progress.UpdateProgress(ioprogress.ProgressData{Text: fmt.Sprintf("%s (%s/s)", units.GetByteSizeString(v, 2), units.GetByteSizeString(speed, 2))})
					}
				},
			},
		},
		PoolName: c.flagStorage,
		Name:     instanceName,
		Config:   c.flagConfig,
		Devices:  c.flagDevice,
		Copy:     c.flagCopy,
	}

	op, err := d.CreateInstanceFromBackup(createArgs)
	if err != nil {
		progress.Done("")
		return err
	}

	// Wait for operation to finish.
	err = cli.CancelableWait(op, &progress)
	if err != nil {
		progress.Done("")
		return err
	}

	progress.Done("")

	return nil
}
