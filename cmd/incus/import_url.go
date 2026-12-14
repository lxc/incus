package main

import (
	"github.com/spf13/cobra"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/cmd/incus/color"
	u "github.com/lxc/incus/v7/cmd/incus/usage"
	"github.com/lxc/incus/v7/internal/i18n"
	"github.com/lxc/incus/v7/shared/api"
	cli "github.com/lxc/incus/v7/shared/cmd"
)

type cmdImportURL struct {
	global *cmdGlobal

	flagStorage string
	flagConfig  []string
	flagDevice  []string
	flagCopy    bool
}

var cmdImportURLUsage = u.Usage{u.RemoteColonOpt, u.URL, u.NewName(u.Instance)}

func (c *cmdImportURL) command() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Use = cli.U("import-url", cmdImportURLUsage...)
	cmd.Short = i18n.G("Import instance backups from a URL")
	cmd.Long = cli.FormatSection(color.DescriptionPrefix, i18n.G(`Import instance backups from a URL.

The server downloads the backup directly, no data goes through the client.`))
	cmd.Example = cli.FormatSection("", i18n.G(`incus import-url https://example.com/backup0.tar.gz u2
    Create a new instance named u2 by having the server download backup0.tar.gz`))

	cmd.RunE = c.run
	cli.AddStringFlag(cmd.Flags(), &c.flagStorage, "storage|s", "", "", i18n.G("Storage pool name"))
	cli.AddStringArrayFlag(cmd.Flags(), &c.flagConfig, "config|c", i18n.G("Config key/value to apply to the new instance (may be passed multiple times)"))
	cli.AddStringArrayFlag(cmd.Flags(), &c.flagDevice, "device|d", i18n.G("New key/value to apply to a specific device (may be passed multiple times)"))
	cli.AddBoolFlag(cmd.Flags(), &c.flagCopy, "copy", i18n.G("Import as a copy, resetting volatile keys like volatile.uuid and MAC addresses"))

	cmd.ValidArgsFunction = func(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	return cmd
}

func (c *cmdImportURL) run(cmd *cobra.Command, args []string) error {
	parsed, err := c.global.Parse(cmdImportURLUsage, cmd, args)
	if err != nil {
		return err
	}

	d := parsed[0].RemoteServer
	sourceURL := parsed[1].String
	instanceName := parsed[2].String

	progress := cli.ProgressRenderer{
		Format: i18n.G("Importing instance: %s"),
		Quiet:  c.global.flagQuiet,
	}

	createArgs := incus.InstanceBackupArgs{
		Source:   &api.BackupSource{Type: "url", URL: sourceURL},
		PoolName: c.flagStorage,
		Name:     instanceName,
		Config:   c.flagConfig,
		Devices:  c.flagDevice,
		Copy:     c.flagCopy,
	}

	op, err := d.CreateInstanceFromBackup(createArgs)
	if err != nil {
		return err
	}

	_, err = op.AddHandler(progress.UpdateOp)
	if err != nil {
		progress.Done("")
		return err
	}

	err = cli.CancelableWait(op, &progress)
	if err != nil {
		progress.Done("")
		return err
	}

	progress.Done("")

	return nil
}
