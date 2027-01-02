package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/lxc/incus/v7/internal/instancewriter"
	internalIO "github.com/lxc/incus/v7/internal/io"
	"github.com/lxc/incus/v7/internal/server/backup"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/operationtype"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	"github.com/lxc/incus/v7/internal/server/storage/drivers"
	"github.com/lxc/incus/v7/internal/server/task"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/archive"
	"github.com/lxc/incus/v7/shared/cancel"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
)

// quotaWriteCloser bounds a stored backup by the project's disk budget.
type quotaWriteCloser struct {
	io.Writer
	io.Closer
}

// backupQuotaWriter wraps a stored backup's file in the project's remaining disk budget.
func backupQuotaWriter(s *state.State, projectName string, f io.WriteCloser) (io.WriteCloser, error) {
	var budget int64

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		budget, err = project.GetSpaceBudget(tx, projectName, "")

		return err
	})
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	return &quotaWriteCloser{Writer: internalIO.NewQuotaWriter(f, budget), Closer: f}, nil
}

// backupDecompress runs a decompressor into the file, bounded by the project's disk budget.
func backupDecompress(decomArgs []string, tarFile *os.File, budget int64) error {
	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		return err
	}

	chCopy := make(chan error, 1)
	go func() {
		_, err := io.Copy(internalIO.NewQuotaWriter(tarFile, budget), pipeReader)
		_ = pipeReader.Close()
		chCopy <- err
	}()

	err = archive.ExtractWithFds(decomArgs[0], decomArgs[1:], nil, nil, pipeWriter)
	_ = pipeWriter.Close()

	copyErr := <-chCopy
	if copyErr != nil {
		return copyErr
	}

	return err
}

// downloadBackup fetches a backup into a temporary file, within the project's backup servers and disk budget.
// The canceler is optional. The caller closes and removes the file. The project budget is returned as is, the steps that follow get it in full as on an upload.
func downloadBackup(ctx context.Context, s *state.State, op *operations.Operation, canceler *cancel.HTTPRequestCanceller, projectName string, poolName string, sourceURL string) (*os.File, int64, error) {
	var budget int64
	var projectConfig map[string]string
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		budget, err = project.GetSpaceBudget(tx, projectName, poolName)
		if err != nil {
			return err
		}

		dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
		if err != nil {
			return err
		}

		projectConfig, err = dbCluster.GetProjectConfig(ctx, tx.Tx(), dbProject.ID)

		return err
	})
	if err != nil {
		return nil, -1, err
	}

	httpClient, err := localUtil.HTTPClient("", s.Proxy)
	if err != nil {
		return nil, -1, err
	}

	// Redirects must stay within the project's allowed backup servers.
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("Stopped after 10 redirects")
		}

		// Replicate the headers.
		req.Header = via[len(via)-1].Header

		return project.CheckBackupSourceURL(projectConfig, req.URL)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, -1, err
	}

	httpReq.Header.Set("User-Agent", version.UserAgent)

	resp, doneCh, err := cancel.CancelableDownload(canceler, httpClient.Do, httpReq)
	if err != nil {
		return nil, -1, redactURLError(err)
	}

	defer close(doneCh)
	defer logger.WarnOnError(resp.Body.Close, "Failed to close backup download")

	if resp.StatusCode != http.StatusOK {
		return nil, -1, fmt.Errorf("Unable to fetch %q: %s", redactURL(resp.Request.URL), resp.Status)
	}

	// Check the start of the file ahead of downloading the rest of it.
	bodyReader := bufio.NewReaderSize(resp.Body, 4096)

	header, err := bodyReader.Peek(263)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, -1, redactURLError(err)
	}

	_, _, _, err = archive.DetectCompressionFile(bytes.NewReader(header))
	if err != nil {
		return nil, -1, api.StatusErrorf(http.StatusBadRequest, "%q isn't a backup: %v", redactURL(resp.Request.URL), err)
	}

	backupFile, err := os.CreateTemp(internalUtil.VarPath("backups"), fmt.Sprintf("%s_", backup.WorkingDirPrefix))
	if err != nil {
		return nil, -1, err
	}

	body := &ioprogress.ProgressReader{
		Reader: bodyReader,
		Tracker: &ioprogress.ProgressTracker{
			Length: resp.ContentLength,
			Handler: func(percent int64, speed int64) {
				_ = op.ExtendMetadata(map[string]any{"download_progress": fmt.Sprintf("%d%% (%s/s)", percent, units.GetByteSizeString(speed, 2))})
			},
		},
	}

	_, err = util.SafeCopy(internalIO.NewQuotaWriter(backupFile, budget), body)
	if err != nil {
		_ = backupFile.Close()
		_ = os.Remove(backupFile.Name())
		return nil, -1, redactURLError(err)
	}

	return backupFile, budget, nil
}

// exportWriteTimeout is how long the client of a direct export may go without accepting data.
const exportWriteTimeout = 5 * time.Minute

// Create a new backup.
func backupCreate(ctx context.Context, s *state.State, args db.InstanceBackup, sourceInst instance.Instance, op *operations.Operation, writer *io.PipeWriter) error {
	l := logger.AddContext(logger.Ctx{"project": sourceInst.Project().Name, "instance": sourceInst.Name(), "name": args.Name})
	l.Debug("Instance backup started")
	defer l.Debug("Instance backup finished")

	reverter := revert.New()
	defer reverter.Fail()

	// Get storage pool.
	pool, err := storagePools.LoadByInstance(s, sourceInst)
	if err != nil {
		return fmt.Errorf("Failed loading instance storage pool: %w", err)
	}

	// Ignore requests for optimized backups when pool driver doesn't support it.
	if args.OptimizedStorage && !pool.Driver().Info().OptimizedBackups {
		args.OptimizedStorage = false
	}

	var b *backup.InstanceBackup

	if args.Name == "" {
		b = backup.NewInstanceBackup(s, sourceInst, 0, "", args.CreationDate, args.ExpiryDate, args.InstanceOnly, args.RootOnly, args.OptimizedStorage)
	} else {
		// Create the database entry.
		var backupID int

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			backupID, err = tx.CreateInstanceBackup(ctx, args)
			return err
		})
		if err != nil {
			if errors.Is(err, db.ErrAlreadyDefined) {
				return fmt.Errorf("Backup %q already exists", args.Name)
			}

			return fmt.Errorf("Insert backup info into database: %w", err)
		}

		reverter.Add(func() {
			_ = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.DeleteInstanceBackup(ctx, backupID)
			})
		})

		// Get the backup struct.
		b, err = instance.BackupLoadByName(s, sourceInst.Project().Name, args.Name)
		if err != nil {
			return fmt.Errorf("Load backup object: %w", err)
		}
	}

	// Detect compression method.
	var compress string
	b.SetCompressionAlgorithm(args.CompressionAlgorithm)
	if b.CompressionAlgorithm() != "" {
		compress = b.CompressionAlgorithm()
	} else {
		var p *api.Project
		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			project, err := dbCluster.GetProject(ctx, tx.Tx(), sourceInst.Project().Name)
			if err != nil {
				return err
			}

			p, err = project.ToAPI(ctx, tx.Tx())

			return err
		})
		if err != nil {
			return err
		}

		if p.Config["backups.compression_algorithm"] != "" {
			compress = p.Config["backups.compression_algorithm"]
		} else {
			compress = s.GlobalConfig.BackupsCompressionAlgorithm()
		}
	}

	// Setup the tarball writer.
	var tarFileWriter io.WriteCloser

	if writer == nil {
		// Create the target path if needed.
		backupsPath := internalUtil.VarPath("backups", "instances", project.Instance(sourceInst.Project().Name, sourceInst.Name()))
		if !util.PathExists(backupsPath) {
			err := os.MkdirAll(backupsPath, 0o700)
			if err != nil {
				return err
			}

			reverter.Add(func() { _ = os.Remove(backupsPath) })
		}

		target := internalUtil.VarPath("backups", "instances", project.Instance(sourceInst.Project().Name, b.Name()))

		l.Debug("Opening backup tarball for writing", logger.Ctx{"path": target})
		tarFileWriter, err = os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("Error opening backup tarball for writing %q: %w", target, err)
		}

		// Hold the stored backup to the project's disk budget.
		tarFileWriter, err = backupQuotaWriter(s, sourceInst.Project().Name, tarFileWriter)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = os.Remove(target) })
	} else {
		tarFileWriter = writer
	}

	defer logger.WarnOnError(tarFileWriter.Close, "Failed to close tarball file writer")

	// Create the tarball, keeping the on-disk owners, ACLs and capabilities.
	tarPipeReader, tarPipeWriter := io.Pipe()
	defer logger.WarnOnError(tarPipeWriter.Close, "Failed to close tarball pipe writer") // Ensure that go routine below always ends.

	// Fail any further tarball writes once the backup gets cancelled.
	stop := context.AfterFunc(ctx, func() { _ = tarPipeReader.CloseWithError(ctx.Err()) })
	defer stop()

	tarWriter := instancewriter.NewInstanceTarWriter(tarPipeWriter, nil)

	// Setup tar writer go routine, with optional compression.
	tarWriterRes := make(chan error, 1)

	backupProgressWriter := &ioprogress.ProgressWriter{
		WriteCloser: tarFileWriter,
		Tracker: &ioprogress.ProgressTracker{
			Handler: func(value, speed int64) {
				_ = op.ExtendMetadata(map[string]any{"create_backup_progress": fmt.Sprintf("%s (%s/s)", units.GetByteSizeString(value, 2), units.GetByteSizeString(speed, 2))})
			},
		},
	}

	go func(resCh chan<- error) {
		l.Debug("Started backup tarball writer")
		defer l.Debug("Finished backup tarball writer")

		var err error
		if compress != "none" {
			err = compressFile(ctx, sourceInst.Project().Name, compress, tarPipeReader, backupProgressWriter)
		} else {
			_, err = util.SafeCopy(backupProgressWriter, tarPipeReader)
		}

		// On failure, fail any further tarball writes to end the export.
		if err != nil {
			_ = tarPipeReader.CloseWithError(err)
		}

		resCh <- err
	}(tarWriterRes)

	// Write index file.
	l.Debug("Adding backup index file")
	err = backupWriteIndex(sourceInst, pool, b.OptimizedStorage(), !b.InstanceOnly(), !b.RootOnly(), tarWriter)
	if err != nil {
		return fmt.Errorf("Error writing backup index file: %w", err)
	}

	err = pool.BackupInstance(sourceInst, tarWriter, b.OptimizedStorage(), !b.InstanceOnly(), !b.RootOnly(), nil)
	if err != nil {
		return fmt.Errorf("Backup create: %w", err)
	}

	// Close off the tarball file.
	err = tarWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tarball writer: %w", err)
	}

	// Close off the tarball pipe writer (this will end the go routine above).
	err = tarPipeWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tarball pipe writer: %w", err)
	}

	err = <-tarWriterRes
	if err != nil {
		return fmt.Errorf("Error writing tarball: %w", err)
	}

	err = tarFileWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tar file: %w", err)
	}

	reverter.Success()
	s.Events.SendLifecycle(sourceInst.Project().Name, lifecycle.InstanceBackupCreated.Event(args.Name, b.Instance(), nil))

	return nil
}

// backupWriteIndex generates an index.yaml file and then writes it to the root of the backup tarball.
func backupWriteIndex(sourceInst instance.Instance, pool storagePools.Pool, optimized bool, snapshots bool, dependentVolumes bool, tarWriter *instancewriter.InstanceTarWriter) error {
	// Indicate whether the driver will include a driver-specific optimized header.
	poolDriverOptimizedHeader := false
	if optimized {
		poolDriverOptimizedHeader = pool.Driver().Info().OptimizedBackupHeader
	}

	backupType := backup.InstanceTypeToBackupType(api.InstanceType(sourceInst.Type().String()))
	if backupType == backup.TypeUnknown {
		return errors.New("Unrecognised instance type for backup type conversion")
	}

	// We only write backup files out for actual instances.
	if sourceInst.IsSnapshot() {
		return errors.New("Cannot generate backup config for snapshots")
	}

	// Immediately return if the instance directory doesn't exist yet.
	if !util.PathExists(sourceInst.Path()) {
		return os.ErrNotExist
	}

	config, err := pool.GenerateInstanceBackupConfig(sourceInst, snapshots, dependentVolumes, nil)
	if err != nil {
		return fmt.Errorf("Failed generating instance backup config: %w", err)
	}

	// Those allowed to export the instance may not be allowed to see the pool config.
	config.StripPoolConfig()

	indexInfo := backup.Info{
		Name:             sourceInst.Name(),
		Pool:             pool.Name(),
		Backend:          pool.Driver().Info().Name,
		Type:             backupType,
		OptimizedStorage: &optimized,
		OptimizedHeader:  &poolDriverOptimizedHeader,
		Config:           config,
	}

	if snapshots {
		indexInfo.Snapshots = make([]string, 0, len(config.Snapshots))
		for _, s := range config.Snapshots {
			indexInfo.Snapshots = append(indexInfo.Snapshots, s.Name)
		}
	}

	// Convert to YAML.
	indexData, err := yaml.Dump(&indexInfo, yaml.WithV2Defaults())
	if err != nil {
		return err
	}

	r := bytes.NewReader(indexData)

	indexFileInfo := instancewriter.FileInfo{
		FileName:    "backup/index.yaml",
		FileSize:    int64(len(indexData)),
		FileMode:    0o644,
		FileModTime: time.Now(),
	}

	// Write to tarball.
	err = tarWriter.WriteFileFromReader(r, &indexFileInfo)
	if err != nil {
		return err
	}

	return nil
}

func pruneExpiredBackupsTask(d *Daemon) (task.Func, task.Schedule) {
	f := func(ctx context.Context) {
		s := d.State()

		opRun := func(op *operations.Operation) error {
			err := pruneExpiredInstanceBackups(ctx, s)
			if err != nil {
				return fmt.Errorf("Failed pruning expired instance backups: %w", err)
			}

			err = pruneExpiredStorageVolumeBackups(ctx, s)
			if err != nil {
				return fmt.Errorf("Failed pruning expired storage volume backups: %w", err)
			}

			err = pruneExpiredStorageBucketBackups(ctx, s)
			if err != nil {
				return fmt.Errorf("Failed pruning expired storage bucket backups: %w", err)
			}

			return nil
		}

		op, err := operations.OperationCreate(s, "", operations.OperationClassTask, operationtype.BackupsExpire, nil, nil, opRun, nil, nil, nil)
		if err != nil {
			logger.Error("Failed creating expired backups operation", logger.Ctx{"err": err})
			return
		}

		logger.Info("Pruning expired backups")
		err = op.Start()
		if err != nil {
			logger.Error("Failed starting expired backups operation", logger.Ctx{"err": err})
			return
		}

		err = op.Wait(ctx)
		if err != nil {
			logger.Error("Failed pruning expired backups", logger.Ctx{"err": err})
			return
		}

		logger.Info("Done pruning expired backups")
	}

	f(context.Background())

	first := true
	schedule := func() (time.Duration, error) {
		interval := time.Hour

		if first {
			first = false
			return interval, task.ErrSkip
		}

		return interval, nil
	}

	return f, schedule
}

func pruneExpiredInstanceBackups(ctx context.Context, s *state.State) error {
	var backups []db.InstanceBackup

	// Get the list of expired backups.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		backups, err = tx.GetExpiredInstanceBackups(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("Unable to retrieve the list of expired instance backups: %w", err)
	}

	for _, b := range backups {
		inst, err := instance.LoadByID(s, b.InstanceID)
		if err != nil {
			return fmt.Errorf("Error loading instance for deleting backup %q: %w", b.Name, err)
		}

		// Ignore instances on other members as the backup file is on theirs.
		if s.ServerClustered && inst.Location() != s.ServerName {
			continue
		}

		instBackup := backup.NewInstanceBackup(s, inst, b.ID, b.Name, b.CreationDate, b.ExpiryDate, b.InstanceOnly, b.RootOnly, b.OptimizedStorage)
		err = instBackup.Delete()
		if err != nil {
			return fmt.Errorf("Error deleting instance backup %q: %w", b.Name, err)
		}
	}

	return nil
}

func volumeBackupCreate(ctx context.Context, s *state.State, args db.StoragePoolVolumeBackup, projectName string, poolName string, volumeName string, writer *io.PipeWriter) error {
	l := logger.AddContext(logger.Ctx{"project": projectName, "storage_volume": volumeName, "name": args.Name})
	l.Debug("Volume backup started")
	defer l.Debug("Volume backup finished")

	reverter := revert.New()
	defer reverter.Fail()

	// Get storage pool.
	pool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return fmt.Errorf("Failed loading storage pool %q: %w", poolName, err)
	}

	// Get the DB volume.
	volume, err := storagePools.VolumeDBGet(pool, projectName, volumeName, drivers.VolumeTypeCustom)
	if err != nil {
		return fmt.Errorf("Failed getting volume record: %w", err)
	}

	contentDBType, err := storagePools.VolumeContentTypeNameToContentType(volume.ContentType)
	if err != nil {
		return err
	}

	contentType, err := storagePools.VolumeDBContentTypeToContentType(contentDBType)
	if err != nil {
		return err
	}

	// Ignore requests for optimized backups when pool driver doesn't support it, or when backing up ISO volumes.
	if args.OptimizedStorage && (!pool.Driver().Info().OptimizedBackups || contentType == drivers.ContentTypeISO) {
		args.OptimizedStorage = false
	}

	var backupRow db.StoragePoolVolumeBackup

	if args.Name == "" {
		backupRow = args
	} else {
		// Create the database entry.
		var backupID int

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			backupID, err = tx.CreateStoragePoolVolumeBackup(ctx, args)
			return err
		})
		if err != nil {
			if errors.Is(err, db.ErrAlreadyDefined) {
				return fmt.Errorf("Backup %q already exists", args.Name)
			}

			return fmt.Errorf("Failed creating backup record: %w", err)
		}

		reverter.Add(func() {
			_ = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.DeleteStoragePoolVolumeBackup(ctx, backupID)
			})
		})

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			backupRow, err = tx.GetStoragePoolVolumeBackup(ctx, projectName, poolName, args.Name)
			return err
		})
		if err != nil {
			return fmt.Errorf("Failed getting backup record: %w", err)
		}
	}

	// Detect compression method.
	var compress string

	backupRow.CompressionAlgorithm = args.CompressionAlgorithm

	if backupRow.CompressionAlgorithm != "" {
		compress = backupRow.CompressionAlgorithm
	} else {
		compress = s.GlobalConfig.BackupsCompressionAlgorithm()
	}

	// Setup the writer.
	var fileWriter io.WriteCloser

	if writer == nil {
		// Create the target path if needed.
		backupsPath := internalUtil.VarPath("backups", "custom", pool.Name(), project.StorageVolume(projectName, volumeName))
		if !util.PathExists(backupsPath) {
			err := os.MkdirAll(backupsPath, 0o700)
			if err != nil {
				return err
			}

			reverter.Add(func() { _ = os.Remove(backupsPath) })
		}

		target := internalUtil.VarPath("backups", "custom", pool.Name(), project.StorageVolume(projectName, backupRow.Name))

		l.Debug("Opening backup file for writing", logger.Ctx{"path": target})
		fileWriter, err = os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("Error opening backup file for writing %q: %w", target, err)
		}

		// Hold the stored backup to the project's disk budget.
		fileWriter, err = backupQuotaWriter(s, projectName, fileWriter)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = os.Remove(target) })
	} else {
		fileWriter = writer
	}

	defer logger.WarnOnError(fileWriter.Close, "Failed to close backup file writer")

	// If dealing with an ISO volume, we want to return it unaltered.
	if contentType == drivers.ContentTypeISO {
		// Fail any further writes once the backup gets cancelled.
		stop := context.AfterFunc(ctx, func() { _ = fileWriter.Close() })
		defer stop()

		err = pool.BackupCustomVolume(projectName, volumeName, instancewriter.NewInstanceRawWriter(fileWriter), backup.DefaultBackupPrefix, backupRow.OptimizedStorage, !backupRow.VolumeOnly, nil)
		if err != nil {
			return fmt.Errorf("Backup create: %w", err)
		}
	} else {
		// Create the tarball.
		tarPipeReader, tarPipeWriter := io.Pipe()
		defer logger.WarnOnError(tarPipeWriter.Close, "Failed to close tarball pipe writer") // Ensure that go routine below always ends.

		// Fail any further tarball writes once the backup gets cancelled.
		stop := context.AfterFunc(ctx, func() { _ = tarPipeReader.CloseWithError(ctx.Err()) })
		defer stop()

		tarWriter := instancewriter.NewInstanceTarWriter(tarPipeWriter, nil)

		// Setup tar writer go routine, with optional compression.
		tarWriterRes := make(chan error, 1)

		go func(resCh chan<- error) {
			l.Debug("Started backup tarball writer")
			defer l.Debug("Finished backup tarball writer")

			var err error
			if compress != "none" {
				err = compressFile(ctx, projectName, compress, tarPipeReader, fileWriter)
			} else {
				_, err = util.SafeCopy(fileWriter, tarPipeReader)
			}

			// On failure, fail any further tarball writes to end the export.
			if err != nil {
				_ = tarPipeReader.CloseWithError(err)
			}

			resCh <- err
		}(tarWriterRes)

		// Write index file.
		l.Debug("Adding backup index file")
		err = volumeBackupWriteIndex(projectName, volumeName, pool, backupRow.OptimizedStorage, !backupRow.VolumeOnly, tarWriter)
		if err != nil {
			return fmt.Errorf("Error writing backup index file: %w", err)
		}

		err = pool.BackupCustomVolume(projectName, volumeName, tarWriter, backup.DefaultBackupPrefix, backupRow.OptimizedStorage, !backupRow.VolumeOnly, nil)
		if err != nil {
			return fmt.Errorf("Backup create: %w", err)
		}

		// Close off the tarball file.
		err = tarWriter.Close()
		if err != nil {
			return fmt.Errorf("Error closing tarball writer: %w", err)
		}

		// Close off the pipe writer (this will end the go routine above).
		err = tarPipeWriter.Close()
		if err != nil {
			return fmt.Errorf("Error closing tarball pipe writer: %w", err)
		}

		err = <-tarWriterRes
		if err != nil {
			return fmt.Errorf("Error writing tarball: %w", err)
		}
	}

	err = fileWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing backup file: %w", err)
	}

	reverter.Success()
	return nil
}

// volumeBackupWriteIndex generates an index.yaml file and then writes it to the root of the backup tarball.
func volumeBackupWriteIndex(projectName string, volumeName string, pool storagePools.Pool, optimized bool, snapshots bool, tarWriter *instancewriter.InstanceTarWriter) error {
	// Indicate whether the driver will include a driver-specific optimized header.
	poolDriverOptimizedHeader := false
	if optimized {
		poolDriverOptimizedHeader = pool.Driver().Info().OptimizedBackupHeader
	}

	config, err := pool.GenerateCustomVolumeBackupConfig(projectName, volumeName, snapshots, nil)
	if err != nil {
		return fmt.Errorf("Failed generating volume backup config: %w", err)
	}

	indexInfo := backup.Info{
		Name:             config.Volume.Name,
		Pool:             pool.Name(),
		Backend:          pool.Driver().Info().Name,
		OptimizedStorage: &optimized,
		OptimizedHeader:  &poolDriverOptimizedHeader,
		Type:             backup.TypeCustom,
		Config:           config,
	}

	if snapshots {
		indexInfo.Snapshots = make([]string, 0, len(config.VolumeSnapshots))
		for _, s := range config.VolumeSnapshots {
			indexInfo.Snapshots = append(indexInfo.Snapshots, s.Name)
		}
	}

	// Convert to YAML.
	indexData, err := yaml.Dump(indexInfo, yaml.WithV2Defaults())
	if err != nil {
		return err
	}

	r := bytes.NewReader(indexData)

	indexFileInfo := instancewriter.FileInfo{
		FileName:    "backup/index.yaml",
		FileSize:    int64(len(indexData)),
		FileMode:    0o644,
		FileModTime: time.Now(),
	}

	// Write to tarball.
	err = tarWriter.WriteFileFromReader(r, &indexFileInfo)
	if err != nil {
		return err
	}

	return nil
}

func pruneExpiredStorageVolumeBackups(ctx context.Context, s *state.State) error {
	var volumeBackups []*backup.VolumeBackup

	// Get the list of expired backups.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		nodeID := tx.GetNodeID()

		backups, err := tx.GetExpiredStorageVolumeBackups(ctx)
		if err != nil {
			return fmt.Errorf("Unable to retrieve the list of expired storage volume backups: %w", err)
		}

		for _, b := range backups {
			vol, err := tx.GetStoragePoolVolumeWithID(ctx, int(b.VolumeID))
			if err != nil {
				logger.Warn("Failed getting storage pool of backup", logger.Ctx{"backup": b.Name, "err": err})
				continue
			}

			// Ignore volumes on other nodes, but include remote pools (NodeID == -1).
			if vol.NodeID != -1 && vol.NodeID != nodeID {
				continue
			}

			volBackup := backup.NewVolumeBackup(s, vol.ProjectName, vol.PoolName, vol.Name, b.ID, b.Name, b.CreationDate, b.ExpiryDate, b.VolumeOnly, b.OptimizedStorage)

			volumeBackups = append(volumeBackups, volBackup)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// The deletion is done outside of the transaction to avoid any unnecessary IO while inside of
	// the transaction.
	for _, b := range volumeBackups {
		err := b.Delete()
		if err != nil {
			return fmt.Errorf("Error deleting storage volume backup %q: %w", b.Name(), err)
		}
	}

	return nil
}

func bucketBackupCreate(ctx context.Context, s *state.State, args db.StoragePoolBucketBackup, projectName string, poolName string, bucketName string, writer *io.PipeWriter) error {
	l := logger.AddContext(logger.Ctx{"project": projectName, "storage_bucket": bucketName, "name": args.Name})
	l.Debug("Bucket backup started")
	defer l.Debug("Bucket backup finished")

	reverter := revert.New()
	defer reverter.Fail()

	pool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return fmt.Errorf("Failed loading storage pool %q: %w", poolName, err)
	}

	var backupRow db.StoragePoolBucketBackup

	if args.Name == "" {
		backupRow = args
	} else {
		// Create the database entry
		var backupID int

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			backupID, err = tx.CreateStoragePoolBucketBackup(ctx, args)
			return err
		})
		if err != nil {
			if errors.Is(err, db.ErrAlreadyDefined) {
				return fmt.Errorf("Backup %q already exists", args.Name)
			}

			return fmt.Errorf("Failed creating backup record: %w", err)
		}

		reverter.Add(func() {
			_ = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.DeleteStoragePoolBucketBackup(ctx, backupID)
			})
		})

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			backupRow, err = tx.GetStoragePoolBucketBackup(ctx, projectName, poolName, args.Name)
			return err
		})
		if err != nil {
			return fmt.Errorf("Failed getting backup record: %w", err)
		}
	}

	// Detect compression method
	var compress string

	backupRow.CompressionAlgorithm = args.CompressionAlgorithm

	if backupRow.CompressionAlgorithm != "" {
		compress = backupRow.CompressionAlgorithm
	} else {
		compress = s.GlobalConfig.BackupsCompressionAlgorithm()
	}

	// Setup the tarball writer.
	var tarFileWriter io.WriteCloser

	if writer == nil {
		// Create the target path if needed.
		backupsPath := internalUtil.VarPath("backups", "buckets", pool.Name(), project.StorageBucket(projectName, bucketName))
		if !util.PathExists(backupsPath) {
			err := os.MkdirAll(backupsPath, 0o700)
			if err != nil {
				return err
			}

			reverter.Add(func() { _ = os.Remove(backupsPath) })
		}

		target := internalUtil.VarPath("backups", "buckets", pool.Name(), project.StorageBucket(projectName, backupRow.Name))

		l.Debug("Opening backup tarball for writing", logger.Ctx{"path": target})
		tarFileWriter, err = os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("Error opening backup tarball for writing %q: %w", target, err)
		}

		// Hold the stored backup to the project's disk budget.
		tarFileWriter, err = backupQuotaWriter(s, projectName, tarFileWriter)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = os.Remove(target) })
	} else {
		tarFileWriter = writer
	}

	defer logger.WarnOnError(tarFileWriter.Close, "Failed to close tarball file writer")

	// Create the tarball.
	tarPipeReader, tarPipeWriter := io.Pipe()
	defer logger.WarnOnError(tarPipeWriter.Close, "Failed to close tarball pipe writer") // Ensure that go routine below always ends.

	// Fail any further tarball writes once the backup gets cancelled.
	stop := context.AfterFunc(ctx, func() { _ = tarPipeReader.CloseWithError(ctx.Err()) })
	defer stop()

	tarWriter := instancewriter.NewInstanceTarWriter(tarPipeWriter, nil)

	// Setup tar writer go routine, with optional compression.
	tarWriterRes := make(chan error, 1)

	go func(resCh chan<- error) {
		l.Debug("Started backup tarball writer")
		defer l.Debug("Finished backup tarball writer")

		var err error
		if compress != "none" {
			err = compressFile(ctx, projectName, compress, tarPipeReader, tarFileWriter)
		} else {
			_, err = util.SafeCopy(tarFileWriter, tarPipeReader)
		}

		// On failure, fail any further tarball writes to end the export.
		if err != nil {
			_ = tarPipeReader.CloseWithError(err)
		}

		resCh <- err
	}(tarWriterRes)

	// Write index file.
	l.Debug("Adding backup index file")
	err = bucketBackupWriteIndex(projectName, bucketName, pool, tarWriter)
	if err != nil {
		return fmt.Errorf("Error writing backup index file: %w", err)
	}

	err = pool.BackupBucket(projectName, bucketName, tarWriter, nil)
	if err != nil {
		return fmt.Errorf("Backup create: %w", err)
	}

	// Close off the tarball file.
	err = tarWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tarball writer: %w", err)
	}

	// Close off the tarball pipe writer (this will end the go routine above).
	err = tarPipeWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tarball pipe writer: %w", err)
	}

	err = <-tarWriterRes
	if err != nil {
		return fmt.Errorf("Error writing tarball: %w", err)
	}

	err = tarFileWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tar file: %w", err)
	}

	reverter.Success()
	return nil
}

// bucketBackupWriteIndex generates an index.yaml file and then writes it to the root of the backup tarball.
func bucketBackupWriteIndex(projectName string, bucketName string, pool storagePools.Pool, tarWriter *instancewriter.InstanceTarWriter) error {
	config, err := pool.GenerateBucketBackupConfig(projectName, bucketName, nil)
	if err != nil {
		return fmt.Errorf("Failed generating storage backup config: %w", err)
	}

	indexInfo := backup.Info{
		Name:    config.Bucket.Name,
		Pool:    pool.Name(),
		Backend: pool.Driver().Info().Name,
		Type:    backup.TypeBucket,
		Config:  config,
	}

	// Convert to YAML.
	indexData, err := yaml.Dump(indexInfo, yaml.WithV2Defaults())
	if err != nil {
		return err
	}

	r := bytes.NewReader(indexData)

	indexFileInfo := instancewriter.FileInfo{
		FileName:    "backup/index.yaml",
		FileSize:    int64(len(indexData)),
		FileMode:    0o644,
		FileModTime: time.Now(),
	}

	// Write to tarball.
	err = tarWriter.WriteFileFromReader(r, &indexFileInfo)
	if err != nil {
		return err
	}

	return nil
}

func pruneExpiredStorageBucketBackups(ctx context.Context, s *state.State) error {
	var bucketBackups []*backup.BucketBackup

	// Get the list of expired backups.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		backups, err := tx.GetExpiredStorageBucketBackups(ctx)
		if err != nil {
			return fmt.Errorf("Unable to retrieve the list of expired storage bucket backups: %w", err)
		}

		for _, b := range backups {
			bucket, err := tx.GetStoragePoolBucketWithID(ctx, int(b.BucketID))
			if err != nil {
				logger.Warn("Failed getting storage pool of backup", logger.Ctx{"backup": b.Name, "err": err})
				continue
			}

			// Ignore buckets on other members, but include remote pools (no location).
			if s.ServerClustered && bucket.Location != "" && bucket.Location != s.ServerName {
				continue
			}

			bucketBackup := backup.NewBucketBackup(s, bucket.Project, bucket.PoolName, bucket.Name, b.ID, b.Name, b.CreationDate, b.ExpiryDate)

			bucketBackups = append(bucketBackups, bucketBackup)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// The deletion is done outside of the transaction to avoid any unnecessary IO while inside of
	// the transaction.
	for _, b := range bucketBackups {
		err := b.Delete()
		if err != nil {
			return fmt.Errorf("Error deleting storage volume backup %q: %w", b.Name(), err)
		}
	}

	return nil
}
