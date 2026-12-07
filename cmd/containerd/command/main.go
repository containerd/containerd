/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package command

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"time"

	"github.com/containerd/containerd/v2/cmd/containerd/server"
	srvconfig "github.com/containerd/containerd/v2/cmd/containerd/server/config"
	_ "github.com/containerd/containerd/v2/core/metrics" // import containerd build info
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/containerd/v2/version"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/log/otel"
	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v3"
	"google.golang.org/grpc/grpclog"
)

const usage = `
                    __        _                     __
  _________  ____  / /_____ _(_)___  ___  _________/ /
 / ___/ __ \/ __ \/ __/ __ ` + "`" + `/ / __ \/ _ \/ ___/ __  /
/ /__/ /_/ / / / / /_/ /_/ / / / / /  __/ /  / /_/ /
\___/\____/_/ /_/\__/\__,_/_/_/ /_/\___/_/   \__,_/

high performance container runtime
`

func init() {
	// Discard grpc logs so that they don't mess with our stdio
	grpclog.SetLoggerV2(grpclog.NewLoggerV2(io.Discard, io.Discard, io.Discard))

	cli.VersionPrinter = func(cmd *cli.Command) {
		_, _ = fmt.Fprintln(cmd.Root().Writer, cmd.Name, version.Package, cmd.Version, version.Revision)
	}

	// Override the default flag descriptions for '--version' and '--help'
	// to align with other flags and start with uppercase.
	cli.VersionFlag = &cli.BoolFlag{
		Name:    "version",
		Aliases: []string{"v"},
		Usage:   "Print the version",

		HideDefault: true,
	}
	cli.HelpFlag = &cli.BoolFlag{
		Name:    "help",
		Aliases: []string{"h"},
		Usage:   "Show help",

		HideDefault: true,
	}
}

// App returns a *cli.Command instance.
func App() *cli.Command {
	return &cli.Command{
		Name:    "containerd",
		Version: version.Version,
		Usage:   usage,
		Description: `
containerd is a high performance container runtime whose daemon can be started
by using this command. If none of the *config*, *publish*, *oci-hook*, or *help* commands
are specified, the default action of the **containerd** command is to start the
containerd daemon in the foreground.


A default configuration is used if no TOML configuration is specified or located
at the default file location. The *containerd config* command can be used to
generate the default configuration for containerd. The output of that command
can be used and modified as necessary as a custom configuration.`,
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Aliases: []string{"c"},
				Usage:   "Path to the configuration file",
				Value:   filepath.Join(defaults.DefaultConfigDir, "config.toml"),
			},
			&cli.StringFlag{
				Name:    "log-level",
				Aliases: []string{"l"},
				Usage:   "Set the logging level [trace, debug, info, warn, error, fatal, panic]",
			},
			&cli.StringFlag{
				Name:    "address",
				Aliases: []string{"a"},
				Usage:   "Address for containerd's GRPC server",
			},
			&cli.StringFlag{
				Name:  "root",
				Usage: "containerd root directory",
			},
			&cli.StringFlag{
				Name:  "state",
				Usage: "containerd state directory",
			},
		}, serviceFlags()...),
		Commands: []*cli.Command{
			configCommand,
			publishCommand,
			ociHook,
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if args := cmd.Args(); args.First() != "" {
				return cli.ShowCommandHelp(ctx, cmd, args.First())
			}

			var (
				start   = time.Now()
				signals = make(chan os.Signal, 2048)
				serverC = make(chan *server.Server, 1)
				config  = defaultConfig()
			)

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			if err := loadConfig(ctx, cmd, config); err != nil {
				return err
			}

			// Apply flags to the config
			if err := applyFlags(cmd, config); err != nil {
				return err
			}

			// Register the tracing hook as soon as config is available. Later startup
			// steps may start goroutines that log, so avoid mutating hooks after hook
			// reads may have begun.
			tracingHook := otel.NewLogrusHook(otel.WithTraceIDField(config.Debug.LogTraceID))
			logrus.StandardLogger().AddHook(tracingHook)

			// Make sure top-level directories are created early.
			if err := server.CreateTopLevelDirectories(config); err != nil {
				return err
			}

			// Stop if we are registering or unregistering against Windows SCM.
			stop, err := registerUnregisterService(config.Root)
			if err != nil {
				log.L.Fatal(err)
			}
			if stop {
				return nil
			}

			done := handleSignals(ctx, signals, serverC, cancel)
			// start the signal handler as soon as we can to make sure that
			// we don't miss any signals during boot
			signal.Notify(signals, handledSignals...)

			// cleanup temp mounts
			if err := setupTempMountLocation(ctx, config.Root); err != nil {
				return err
			}
			// Unmount the self-bind mount created for the temp mount location on daemon shutdown
			// so the directory is not left mounted after containerd exits.
			defer func() {
				if err := mount.UnmountTempMountLocation(); err != nil {
					log.G(ctx).WithError(err).Warn("unmounting temp mount location")
				}
			}()

			log.G(ctx).WithFields(log.Fields{
				"version":  version.Version,
				"revision": version.Revision,
			}).Info("starting containerd")

			type srvResp struct {
				s   *server.Server
				err error
			}

			// run server initialization in a goroutine so we don't end up blocking important things like SIGTERM handling
			// while the server is initializing.
			// As an example, opening the bolt database blocks forever if a containerd instance
			// is already running, which must then be forcibly terminated (SIGKILL) to recover.
			chsrv := make(chan srvResp)
			go func() {
				defer close(chsrv)

				// TODO: When to set grpc address from flag? Migration should be done first
				srv, err := server.New(ctx, config)
				if err != nil {
					select {
					case chsrv <- srvResp{err: err}:
					case <-ctx.Done():
					}
					return
				}

				// Launch as a Windows Service if necessary
				if err := launchService(srv, done); err != nil {
					log.L.Fatal(err)
				}
				select {
				case <-ctx.Done():
					srv.Stop()
				case chsrv <- srvResp{s: srv}:
				}
			}()

			var srv *server.Server
			select {
			case <-ctx.Done():
				return ctx.Err()
			case r := <-chsrv:
				if r.err != nil {
					return r.err
				}
				srv = r.s
			}

			// We don't send the server down serverC directly in the goroutine above because we need it lower down.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case serverC <- srv:
			}

			if err := srv.Start(ctx); err != nil {
				return err
			}

			readyC := make(chan struct{})
			go func() {
				srv.Wait()
				close(readyC)
			}()

			select {
			case <-readyC:
				if err := notifyReady(ctx); err != nil {
					log.G(ctx).WithError(err).Warn("notify ready failed")
				}
				log.G(ctx).Infof("containerd successfully booted in %fs", time.Since(start).Seconds())
				<-done
			case <-done:
			}
			return nil
		},
	}
}

func applyFlags(cmd *cli.Command, config *srvconfig.Config) error {
	// the order for config vs flag values is that flags will always override
	// the config values if they are set
	if err := setLogLevel(cmd, config); err != nil {
		return err
	}
	if err := setLogFormat(config); err != nil {
		return err
	}

	for _, v := range []struct {
		name string
		d    *string
	}{
		{
			name: "root",
			d:    &config.Root,
		},
		{
			name: "state",
			d:    &config.State,
		},
	} {
		if s := cmd.String(v.name); s != "" {
			*v.d = s
			if v.name == "root" || v.name == "state" {
				absPath, err := filepath.Abs(s)
				if err != nil {
					return err
				}
				*v.d = absPath
			}
		}
	}

	if s := cmd.String("address"); s != "" {
		var (
			grpcConfig  map[string]any
			ttrpcConfig map[string]any
		)
		v, ok := config.Plugins["io.containerd.server.v1.grpc"]
		if !ok {
			grpcConfig = make(map[string]any)
		} else if grpcConfig, ok = v.(map[string]any); !ok {
			return fmt.Errorf("grpc plugin has invalid configuration: %w", errdefs.ErrInvalidArgument)
		}
		grpcConfig["address"] = s
		config.Plugins["io.containerd.server.v1.grpc"] = grpcConfig

		_, ok = config.Plugins["io.containerd.server.v1.ttrpc"]
		if !ok {
			ttrpcConfig = map[string]any{
				"address": s + ".ttrpc",
			}
			if uid, ok := grpcConfig["uid"]; ok {
				ttrpcConfig["uid"] = uid
			}
			if gid, ok := grpcConfig["gid"]; ok {
				ttrpcConfig["gid"] = gid
			}
			config.Plugins["io.containerd.server.v1.ttrpc"] = ttrpcConfig
		}
	}

	applyPlatformFlags(cmd)

	return nil
}

func setLogLevel(cmd *cli.Command, config *srvconfig.Config) error {
	l := cmd.String("log-level")
	if l == "" {
		l = config.Debug.Level
	}
	if l != "" {
		return log.SetLevel(l)
	}
	return nil
}

func setLogFormat(config *srvconfig.Config) error {
	f := log.OutputFormat(config.Debug.Format)
	if f == "" {
		f = log.TextFormat
	}

	return log.SetFormat(f)
}

func setupTempMountLocation(ctx context.Context, root string) error {
	return setupTempMountLocationWithOps(
		ctx,
		filepath.Join(root, "tmpmounts"),
		mount.SetTempMountLocation,
		mount.CleanupTempMounts,
	)
}

func setupTempMountLocationWithOps(
	ctx context.Context,
	location string,
	setLocation func(string) error,
	cleanup func(int) ([]error, error),
) error {
	if err := setLocation(location); err != nil {
		return fmt.Errorf("creating temp mount location: %w", err)
	}
	// unmount all temp mounts on boot for the server
	warnings, err := cleanup(0)
	if err != nil {
		log.G(ctx).WithError(err).Error("unmounting temp mounts")
	}
	for _, w := range warnings {
		log.G(ctx).WithError(w).Warn("cleanup temp mount")
	}
	if err == nil && len(warnings) == 0 {
		// Retry isolation in case a transient busy leftover submount caused the
		// initial SetTempMountLocation call to skip creating the self-bind.
		// When already isolated this is an idempotent no-op.
		if err := setLocation(location); err != nil {
			log.G(ctx).WithError(err).Warn("retrying temp mount location isolation after cleanup")
		}
	}
	return nil
}

func dumpStacks(writeToFile bool) {
	var (
		buf       []byte
		stackSize int
	)
	bufferLen := 16384
	for stackSize == len(buf) {
		buf = make([]byte, bufferLen)
		stackSize = runtime.Stack(buf, true)
		bufferLen *= 2
	}
	buf = buf[:stackSize]
	log.L.Infof("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===", buf)

	if writeToFile {
		// Also write to file to aid gathering diagnostics
		name := filepath.Join(os.TempDir(), fmt.Sprintf("containerd.%d.stacks.log", os.Getpid()))
		f, err := os.Create(name)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.WriteString(string(buf))
		log.L.Infof("goroutine stack dump written to %s", name)
	}
}
