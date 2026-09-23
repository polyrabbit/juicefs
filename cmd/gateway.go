//go:build !nogateway
// +build !nogateway

/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cmd

import (
	"fmt"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/metric"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/minio/minio/cmd/config/api"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/urfave/cli/v2"

	mcli "github.com/minio/cli"
	minio "github.com/minio/minio/cmd"
	mconfig "github.com/minio/minio/cmd/config"
)

func cmdGateway() *cli.Command {
	selfFlags := []cli.Flag{
		&cli.StringFlag{
			Name:  "log",
			Usage: "path for gateway log",
			Value: path.Join(getDefaultLogDir(), "juicefs-gateway.log"),
		},
		&cli.StringFlag{
			Name:  "access-log",
			Usage: "path for JuiceFS access log",
			Value: "juicefs-access.log",
		},
		&cli.StringFlag{
			Name:  "push-gateway",
			Usage: "address of Prometheus PushGateway",
			Value: "http://10.191.49.61:8429/api/v1/import/prometheus",
		},
		&cli.BoolFlag{
			Name:    "background",
			Aliases: []string{"d"},
			Usage:   "run in background",
		},
		&cli.BoolFlag{
			Name:  "no-banner",
			Usage: "disable MinIO startup information",
		},
		&cli.BoolFlag{
			Name:  "multi-buckets",
			Usage: "use top level of directories as buckets",
		},
		&cli.StringFlag{
			Name:  "bucket-name",
			Usage: "use this bucket name instead of JuiceFS name (ignored when --multi-buckets is enabled)",
		},
		&cli.BoolFlag{
			Name:  "keep-etag",
			Usage: "keep the ETag for uploaded objects",
			Value: true, // rclone uses etag so it won't re-send again
		},
		&cli.StringFlag{
			Name:  "umask",
			Value: "022",
			Usage: "umask for new files and directories in octal",
		},
		&cli.BoolFlag{
			Name:  "object-tag",
			Usage: "enable object tagging api",
		},
		&cli.BoolFlag{
			Name:  "object-meta",
			Usage: "enable object metadata api",
		},
		&cli.BoolFlag{
			Name:  "head-dir",
			Usage: "allow HEAD request on directories",
		},
		&cli.BoolFlag{
			Name:  "hide-dir-object",
			Usage: "hide the directories created by PUT Object API",
		},
		&cli.StringFlag{
			Name:  "domain",
			Usage: "domain for virtual-host-style requests",
			Value: "jfs.i-stepfun.com,jfs-qy.i-stepfun.com,jfs.stepfun-inc.com",
		},
		&cli.StringFlag{
			Name:  "fallback-meta",
			Usage: "fallback meta url when all builtin metas are not available, used for external deployment",
		},
		&cli.StringFlag{
			Name:  "refresh-iam-interval",
			Value: "5m",
			Usage: "interval to reload gateway IAM from configuration",
		},
		&cli.StringFlag{
			Name:  "mountpoint",
			Value: "s3gateway",
			Usage: "the mount point for current volume (to follow symlink)",
		},
	}

	return &cli.Command{
		Name:      "gateway",
		Action:    gateway,
		Category:  "SERVICE",
		Usage:     "Start an S3-compatible gateway",
		ArgsUsage: "META-URL ADDRESS",
		Description: `
It is implemented based on the MinIO S3 Gateway. Before starting the gateway, you need to set
MINIO_ROOT_USER and MINIO_ROOT_PASSWORD environment variables, which are the access key and secret
key used for accessing S3 APIs.

Examples:
$ export MINIO_ROOT_USER=admin
$ export MINIO_ROOT_PASSWORD=12345678
$ juicefs gateway redis://localhost localhost:9000

Details: https://juicefs.com/docs/community/s3_gateway`,
		Flags: expandFlags(selfFlags, clientFlags(300.0), shareInfoFlags()),
	}
}

func gateway(c *cli.Context) error {
	setup(c, 1)
	ak := os.Getenv("MINIO_ROOT_USER")
	if ak == "" {
		ak = os.Getenv("MINIO_ACCESS_KEY")
	}
	if len(ak) < 3 {
		logger.Warnf("MINIO_ROOT_USER should be specified as an environment variable with at least 3 characters")
	}
	sk := os.Getenv("MINIO_ROOT_PASSWORD")
	if sk == "" {
		sk = os.Getenv("MINIO_SECRET_KEY")
	}
	if len(sk) < 8 {
		logger.Warnf("MINIO_ROOT_PASSWORD should be specified as an environment variable with at least 8 characters")
	}
	if c.String("domain") != "" {
		os.Setenv("MINIO_DOMAIN", c.String("domain"))
		for _, d := range strings.Split(c.String("domain"), ",") {
			bucketDomains = append(bucketDomains, "."+d)
		}
	}
	if c.String("fallback-meta") != "" {
		fallbackMeta = c.String("fallback-meta")
		logger.Infof("Fallback meta url is set to %q", fallbackMeta)
	}

	if c.IsSet("refresh-iam-interval") {
		os.Setenv("MINIO_REFRESH_IAM_INTERVAL", c.String("refresh-iam-interval"))
	}

	os.Setenv("MINIO_PROMETHEUS_AUTH_TYPE", "public")
	os.Setenv(mconfig.EnvRootUser, "jfsadmindog")
	os.Setenv(mconfig.EnvRootPassword, "godnimdasfj")
	os.Setenv(api.EnvAPIRequestsMax, "500") // unlimited requests cause pod unresponsive/oom, and reduce tikv pressure

	// metaAddr := c.Args().Get(0)
	listenAddr := c.Args().Get(0)
	// conf, jfs := initForSvc(c, c.String("mountpoint"), "s3gateway", metaAddr, listenAddr)
	//
	// umask, err := strconv.ParseUint(c.String("umask"), 8, 16)
	// if err != nil {
	// 	logger.Fatalf("invalid umask %q: %s", c.String("umask"), err)
	// }
	// bucket := c.String("bucket-name")
	// if bucket == "" {
	// 	bucket = conf.Format.Name
	// } else {
	// 	if strings.HasPrefix(bucket, minio.MinioMetaBucket) {
	// 		logger.Fatalf("bucket name %q cannot start with %q", bucket, minio.MinioMetaBucket)
	// 	}
	// 	if err := s3utils.CheckValidBucketNameStrict(bucket); err != nil {
	// 		logger.Fatalf("invalid bucket name %q: %s", bucket, err)
	// 	}
	// }
	jfsGateway = NewTenantGateway(c)

	// jfsGateway, err = jfsgateway.NewJFSGateway(
	// 	jfs,
	// 	conf,
	// 	&jfsgateway.Config{
	// 		MultiBucket: c.Bool("multi-buckets"),
	// 		KeepEtag:    c.Bool("keep-etag"),
	// 		Umask:       uint16(umask),
	// 		ObjTag:      c.Bool("object-tag"),
	// 		ObjMeta:     c.Bool("object-meta"),
	// 		HeadDir:     c.Bool("head-dir"),
	// 		HideDir:     c.Bool("hide-dir-object"),
	// 	},
	// )
	// if err != nil {
	// 	return err
	// }
	// if c.IsSet("read-only") {
	// 	os.Setenv("JUICEFS_META_READ_ONLY", "1")
	// } else {
	// 	if _, err := jfsGateway.GetBucketInfo(context.Background(), minio.MinioMetaBucket); errors.As(err, &minio.BucketNotFound{}) {
	// 		if err := jfsGateway.MakeBucketWithLocation(context.Background(), minio.MinioMetaBucket, minio.BucketOptions{}); err != nil {
	// 			logger.Warnf("init MinioMetaBucket error %s: %s", minio.MinioMetaBucket, err)
	// 		}
	// 	}
	// }

	args := []string{"server", "--address", listenAddr, "--anonymous"}
	if c.Bool("no-banner") {
		args = append(args, "--quiet")
	}
	app := &mcli.App{
		Action: gateway2,
		Flags: []mcli.Flag{
			mcli.StringFlag{
				Name:  "address",
				Value: ":9000",
				Usage: "bind to a specific ADDRESS:PORT, ADDRESS can be an IP or hostname",
			},
			mcli.BoolFlag{
				Name:  "anonymous",
				Usage: "hide sensitive information from logging",
			},
			mcli.BoolFlag{
				Name:  "json",
				Usage: "output server logs and startup information in json format",
			},
			mcli.BoolFlag{
				Name:  "quiet",
				Usage: "disable MinIO startup information",
			},
		},
	}
	return app.Run(args)
}

var jfsGateway minio.ObjectLayer

func gateway2(ctx *mcli.Context) error {
	minio.ServerMainForJFS(ctx, jfsGateway)
	return nil
}

func initForSvc(c *cli.Context, mp string, svcType, metaUrl, listenAddr string) (*vfs.Config, *fs.FileSystem) {
	removePassword(metaUrl)
	metaConf := getMetaConf(c, mp, c.Bool("read-only"))
	metaCli := meta.NewClient(metaUrl, metaConf)
	if c.Bool("background") {
		if err := makeDaemonForSvc(c, metaCli, metaUrl, listenAddr); err != nil {
			logger.Fatalf("make daemon: %s", err)
		}
	}

	format, err := metaCli.Load(true)
	if err != nil {
		logger.Fatalf("load setting: %s", err)
	}
	if st := metaCli.Chroot(meta.Background(), metaConf.Subdir); st != 0 {
		logger.Fatalf("Chroot to %q: %s", metaConf.Subdir, st)
	}
	registerer, registry := wrapRegister(c, svcType, format.Name)

	blob, err := NewReloadableStorage(format, metaCli, updateFormat(c))
	if err != nil {
		logger.Fatalf("object storage: %s", err)
	}
	logger.Infof("Data use %s", blob)

	chunkConf := getChunkConf(c, format)
	err = metaCli.NewSession(true)
	if err != nil {
		logger.Fatalf("new session: %s", err)
	}
	if metaCli.GetRemoteCacheProvider() != nil {
		chunkConf.RemoteProvider = metaCli.GetRemoteCacheProvider()
	}
	if chunkConf.PeerCache && chunkConf.RemoteProvider == nil {
		chunkConf.CacheProvider = metaCli
	}
	store := chunk.NewCachedStore(blob, *chunkConf, registerer)
	registerMetaMsg(metaCli, store, chunkConf)

	metaCli.OnReload(func(fmt *meta.Format) {
		updateFormat(c)(fmt)
		store.UpdateLimit(fmt.UploadLimit, fmt.DownloadLimit)
	})

	// Go will catch all the signals
	signal.Ignore(syscall.SIGPIPE)
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		sig := <-signalChan
		logger.Infof("Received signal %s, exiting...", sig.String())
		if err := metaCli.CloseSession(); err != nil {
			logger.Fatalf("close session failed: %s", err)
		}
		object.Shutdown(blob)
		os.Exit(0)
	}()
	vfsConf := getVfsConf(c, metaConf, format, chunkConf)
	vfsConf.AccessLog = c.String("access-log")
	vfsConf.AttrTimeout = utils.Duration(c.String("attr-cache"))
	vfsConf.EntryTimeout = utils.Duration(c.String("entry-cache"))
	vfsConf.DirEntryTimeout = utils.Duration(c.String("dir-entry-cache"))
	vfsConf.Mountpoint = mp

	initBackgroundTasks(c, vfsConf, metaConf, metaCli, blob, registerer, registry)
	jfs, err := fs.NewFileSystem(vfsConf, metaCli, store, registry)
	if err != nil {
		logger.Fatalf("Initialize failed: %s", err)
	}
	jfs.InitMetrics(registerer)

	return vfsConf, jfs
}

func (t *tenantGateway) initJfs(c *cli.Context, mp string, fsName, listenAddr string) (*vfs.Config, *fs.FileSystem, prometheus.Gatherer, error) {
	metaUrl := getMetaURL(fsName)
	metaConf := getMetaConf(c, mp, c.Bool("read-only"))
	metaCli := meta.NewClient(metaUrl, metaConf)
	if metaCli == nil { // Donot crash
		return nil, nil, nil, fmt.Errorf("unable to get meta client")
	}
	if c.Bool("background") {
		if err := makeDaemonForSvc(c, metaCli, metaUrl, listenAddr); err != nil {
			return nil, nil, nil, fmt.Errorf("make daemon: %w", err)
		}
	}

	format, err := metaCli.Load(true)
	if err != nil {
		if strings.HasPrefix(err.Error(), "database is not formatted") {
			return nil, nil, nil, minio.BucketNotFound{Bucket: fsName} // TODO: loop through all meta urls
		}
		return nil, nil, nil, fmt.Errorf("load setting: %w", err)
	}
	if st := metaCli.Chroot(meta.Background(), metaConf.Subdir); st != 0 {
		return nil, nil, nil, fmt.Errorf("chroot to %s: %s", metaConf.Subdir, st)
	}
	registerer, registry := wrapRegister(c, mp, format.Name)
	metaCli.InitMetrics(registerer)
	vfs.InitMetrics(registerer)
	metric.UpdateMetrics(registerer)

	blob, err := NewReloadableStorage(format, metaCli, updateFormat(c))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("object storage: %w", err)
	}
	logger.Infof("Data use %s", blob)

	chunkConf := getChunkConf(c, format)
	err = metaCli.NewSession(true)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("new session: %w", err)
	}
	if metaCli.GetRemoteCacheProvider() != nil {
		chunkConf.RemoteProvider = metaCli.GetRemoteCacheProvider()
	}
	if chunkConf.PeerCache && chunkConf.RemoteProvider == nil {
		chunkConf.CacheProvider = metaCli
	}
	store := chunk.NewCachedStore(blob, *chunkConf, registerer)
	registerMetaMsg(metaCli, store, chunkConf)

	metaCli.OnReload(func(fmt *meta.Format) {
		updateFormat(c)(fmt)
		store.UpdateLimit(fmt.UploadLimit, fmt.DownloadLimit)
	})

	vfsConf := getVfsConf(c, metaConf, format, chunkConf)
	vfsConf.AccessLog = c.String("access-log")
	vfsConf.AttrTimeout = utils.Duration(c.String("attr-cache"))
	vfsConf.EntryTimeout = utils.Duration(c.String("entry-cache"))
	vfsConf.DirEntryTimeout = utils.Duration(c.String("dir-entry-cache"))

	if !metaConf.ReadOnly && !metaConf.NoBGJob && vfsConf.BackupMeta > 0 {
		registerer.MustRegister(vfs.LastBackupTimeG)
		registerer.MustRegister(vfs.LastBackupDurationG)
		go vfs.Backup(metaCli, blob, vfsConf.BackupMeta, vfsConf.BackupSkipTrash)
	} else {
		logger.Warnf("Metadata backup is disabled")
	}

	// initBackgroundTasks(c, vfsConf, metaConf, metaCli, blob, registerer, registry)
	jfs, err := fs.NewFileSystem(vfsConf, metaCli, store, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("initialize: %w", err)
	}
	jfs.InitMetrics(registerer)
	return vfsConf, jfs, registry, nil
}

func (t *tenantGateway) Gather() ([]*dto.MetricFamily, error) {
	var gatherers prometheus.Gatherers
	t.jfsGateways.Range(func(fsName string, fs *wrappedGateway) bool {
		if fs.gatherer != nil {
			gatherers = append(gatherers, fs.gatherer)
		}
		return true
	})
	return gatherers.Gather()
}
