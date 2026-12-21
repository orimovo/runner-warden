package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	dockerclient "github.com/docker/docker/client"
	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/backend/docker"
	"github.com/orimovo/runner-warden/internal/backend/hostpool"
	"github.com/orimovo/runner-warden/internal/backend/linuxhost"
	"github.com/orimovo/runner-warden/internal/backend/tartvm"
	"github.com/orimovo/runner-warden/internal/backend/winvm"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/imagegc"
	"github.com/orimovo/runner-warden/internal/naming"
	"github.com/orimovo/runner-warden/internal/platform/linux"
	"github.com/orimovo/runner-warden/internal/pulllock"
)

func daemonCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the service (used by the systemd unit)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := resolveInstance()
			if err != nil {
				return err
			}
			boot := newLogger("info")
			// A config written by config sync has to prove it starts: an
			// error before the daemon is up puts the last good one back.
			configsync.Starting(inst, boot)
			err = runDaemon(cmd.Context(), inst)
			switch {
			case cmd.Context().Err() != nil: // stopping: never start again
				if errors.Is(err, daemon.ErrRestart) {
					return nil
				}
				return err
			case errors.Is(err, daemon.ErrRestart):
			case err != nil && configsync.Failed(inst, err, boot):
			default:
				return err
			}
			return reexec()
		},
	}
}

// reexec starts this program again in the same process, so a new config
// takes effect without systemd seeing a restart. Every descriptor Go opens
// is close-on-exec.
func reexec() error {
	exe := os.Args[0]
	if !filepath.IsAbs(exe) {
		var err error
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	return syscall.Exec(exe, os.Args, os.Environ()) //nolint:gosec // this program, with the arguments it was started with
}

// runDaemon loads the config and runs the service until ctx ends or it asks
// to restart (daemon.ErrRestart).
func runDaemon(ctx context.Context, inst string) error {
	cfg, err := config.Load(config.Path(inst))
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)
	// Renew before constructing runner clients after a long shutdown.
	if _, _, err := ghlink.Refresh(ctx, cfg.Instance, cfg.GitHub.TokenFile); err != nil {
		log.Warn("GitHub link renewal failed", "error", err)
	}
	token, err := gh.Token(cfg.GitHub.TokenFile)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if cfg.Linux.Enabled {
		if err := linux.EnsureSlice(naming.Slice(cfg.Instance), int64(cfg.Limits.MemoryBudget), int64(cfg.Limits.SwapMax)); err != nil {
			return fmt.Errorf("job slice: %w", err)
		}
	}
	ghcrToken := registryToken(cfg)
	binds, env, err := prepareCaches(cfg.Caches)
	if err != nil {
		return err
	}
	loops := map[string]func(context.Context) error{}
	var localGC atomic.Pointer[imagegc.Collector] // set by MakeBackends, read by cleanup requests
	var d *daemon.Daemon
	if runtime.GOOS == "linux" {
		guard := sessionGuard(ctx, cfg, log.With("component", "sessions"))
		loops["sessions"] = func(ctx context.Context) error { guard.Loop(ctx); return ctx.Err() }
	}
	// Backends' own installs and VM starts are operations a restart waits
	// for; d is set before any backend runs one.
	opGuard := core.OpGuard(func(name string) (func(), error) {
		if d == nil {
			return func() {}, nil
		}
		return d.BeginOp(name)
	})
	syncer := configsync.New(configsync.Options{
		Instance: cfg.Instance, Current: cfg, Log: log.With("component", "config-sync"),
		Restart: func(reason string) { d.RequestRestart(reason) },
	})
	d, err = daemon.New(daemon.Options{
		Config:     cfg,
		Log:        log,
		Token:      token,
		ConfigSync: syncer,
		Started:    syncer.Started,
		MakeBackends: func(hostID string) (map[core.OS]core.Backend, daemon.WindowsPool, error) {
			bs := map[core.OS]core.Backend{}
			if cfg.Linux.Enabled {
				b, err := docker.New(docker.Config{
					Instance:         cfg.Instance,
					Prefix:           cfg.Prefix,
					HostID:           hostID,
					StateDir:         cfg.StateDir,
					Image:            cfg.Linux.RunnerImage(),
					DockerSocket:     cfg.Linux.DockerSocket,
					Slice:            naming.Slice(cfg.Instance),
					RunnerUID:        cfg.Linux.RunnerUID,
					TmpfsSize:        int64(cfg.Linux.TmpfsSize),
					OOMScoreAdj:      cfg.Linux.OOMScoreAdj,
					HookBinary:       exe,
					HookDir:          daemon.HookDir(cfg.Instance),
					AllowedBinds:     cfg.Linux.AllowedBinds,
					PersistentNames:  cfg.Linux.PersistentNames,
					CacheBinds:       binds,
					CacheEnv:         env,
					Builds:           cfg.Linux.BuiltImages(),
					RegistryAuthFile: config.RegistryAuthPath(cfg.Instance),
					GHCRToken:        ghcrToken,
					LogLevel:         cfg.LogLevel,
					Log:              log.With("backend", "linux"),
				})
				if err != nil {
					return nil, nil, err
				}
				bs[core.Linux] = b
				if len(cfg.Linux.Hosts) > 0 {
					pool, err := newLinuxHosts(cfg, hostID, exe, b, ghcrToken, opGuard, log)
					if err != nil {
						return nil, nil, err
					}
					bs[core.Linux] = pool
					loops["linux-hosts"] = func(ctx context.Context) error { pool.Loop(ctx); return ctx.Err() }
				}
				dc, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("unix://"+cfg.Linux.DockerSocket), dockerclient.WithAPIVersionNegotiation())
				if err != nil {
					return nil, nil, err
				}
				// In-process proxies (no systemd) pause through the backend;
				// out-of-process ones through the shared lock file.
				gc, err := imagegc.New(imagegc.Config{
					Docker:        dc,
					Gates:         []imagegc.PullGate{b.PullGate(), pulllock.NewGate(pulllock.New(docker.PullLockPath(cfg.StateDir)))},
					HighWatermark: cfg.ImageGC.HighWatermark,
					Interval:      cfg.ImageGC.Interval.D(),
					UnusedFor:     cfg.ImageGC.UnusedFor.D(),
					Protect:       []string{cfg.Linux.RunnerImage()},
					Log:           log.With("component", "imagegc"),
					Volumes: imagegc.VolumeConfig{
						Enabled: cfg.VolumeGC.Enabled,
						MinAge:  cfg.VolumeGC.MinAge.D(),
						Keep:    cfg.VolumeGC.Keep,
						DryRun:  cfg.VolumeGC.DryRun,
					},
					Stamp: filepath.Join(cfg.StateDir, "imagegc.last"),
				})
				if err != nil {
					return nil, nil, err
				}
				loops["imagegc"] = func(ctx context.Context) error { gc.Loop(ctx); return ctx.Err() }
				localGC.Store(gc)
			}
			if cfg.MacOS.Enabled {
				pool, err := newMacHosts(cfg, hostID, opGuard, log)
				if err != nil {
					return nil, nil, err
				}
				bs[core.MacOS] = pool
				loops["mac-hosts"] = func(ctx context.Context) error { pool.Loop(ctx); return ctx.Err() }
			}
			var win daemon.WindowsPool
			if cfg.Windows.Enabled {
				p, err := newWindowsPool(cfg, hostID, log)
				if err != nil {
					return nil, nil, err
				}
				p.SetGuard(opGuard)
				bs[core.Windows] = p
				win = p
			}
			return bs, win, nil
		},
		Loops: loops,
		DiskGC: func() daemon.DiskGC {
			if gc := localGC.Load(); gc != nil {
				return gc
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		loops["auto-update"] = func(ctx context.Context) error { return d.AutoUpdate(ctx, latestTag) }
	}
	loops["github-renewal"] = func(ctx context.Context) error {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				renewed, runnerChanged, err := ghlink.Refresh(ctx, cfg.Instance, cfg.GitHub.TokenFile)
				if err != nil {
					log.Warn("GitHub link renewal failed", "error", err)
				}
				if runnerChanged {
					d.RequestRestart("GitHub runner token renewed")
				} else if renewed {
					syncer.Wake()
				}
			}
		}
	}
	return d.Run(ctx)
}

// registryToken is the GitHub token that pulls ghcr.io images, here and on
// linked hosts, wherever no `registry login ghcr.io` is stored: the GitHub
// link from the wizard, else the instance's own token. github.registry =
// "off" turns both off.
func registryToken(cfg *config.Config) func() string {
	return func() string {
		if cfg.GitHub.Registry == config.RegistryOff {
			return ""
		}
		if t := ghlink.Token(cfg.Instance); t != "" {
			return t
		}
		t, _ := gh.Token(cfg.GitHub.TokenFile)
		return t
	}
}

// prepareCaches creates cache directories with the configured owner and
// mode and returns the binds and env vars for runners and job containers.
func prepareCaches(caches []config.Cache) ([]string, map[string]string, error) {
	var binds []string
	env := map[string]string{}
	for _, c := range caches {
		if c.Mode != "shared" {
			return nil, nil, fmt.Errorf("cache %q: mode %q is not supported yet; use shared", c.Name, c.Mode)
		}
		mode, err := strconv.ParseUint(c.DirMode, 8, 32)
		if err != nil {
			return nil, nil, fmt.Errorf("cache %q: dir_mode: %w", c.Name, err)
		}
		if err := os.MkdirAll(c.HostPath, 0o755); err != nil { //nolint:gosec // bind-mount source dirs must be traversable by the container user
			return nil, nil, err
		}
		if err := os.Chown(c.HostPath, c.UID, c.GID); err != nil && !errors.Is(err, fs.ErrPermission) {
			return nil, nil, err
		}
		perm := fs.FileMode(mode) & fs.ModePerm
		if mode&0o2000 != 0 {
			perm |= fs.ModeSetgid
		}
		if err := os.Chmod(c.HostPath, perm); err != nil && !errors.Is(err, fs.ErrPermission) {
			return nil, nil, err
		}
		binds = append(binds, c.HostPath+":"+c.ContainerPath)
		if c.Env != "" {
			env[c.Env] = c.ContainerPath
		}
	}
	return binds, env, nil
}

// newLinuxHosts wraps this host's Docker backend with the [[linux.host]]
// machines, reached over SSH with linux.ssh_key_file.
func newLinuxHosts(cfg *config.Config, hostID, exe string, local *docker.Backend, ghcrToken func() string, guard core.OpGuard, log *slog.Logger) (*hostpool.Pool, error) {
	signer, _, err := winvm.EnsureKey(cfg.Linux.SSHKeyFile)
	if err != nil {
		return nil, fmt.Errorf("linux host ssh key: %w", err)
	}
	agent := linuxhost.AgentConfig{
		Instance: cfg.Instance, Prefix: cfg.Prefix, HostID: hostID, Image: cfg.Linux.RunnerImage(),
		RunnerUID: cfg.Linux.RunnerUID, TmpfsSize: int64(cfg.Linux.TmpfsSize), OOMScoreAdj: cfg.Linux.OOMScoreAdj,
		AllowedBinds: cfg.Linux.AllowedBinds, Caches: cfg.Caches, LogLevel: cfg.LogLevel,
		Builds: cfg.Linux.BuiltImages(),
	}
	var hosts []hostpool.Member
	for _, h := range cfg.Linux.Hosts {
		hosts = append(hosts, linuxhost.NewHost(linuxhost.HostConfig{
			Name: h.Name, Exec: h.Exec, Binary: h.Binary, Agent: agent, Version: version, Self: exe,
			RegistryToken: ghcrToken, Guard: guard,
			Cmd: winvm.NewSSHCommander(winvm.SSHConfig{
				Addr: h.SSHAddr(), User: h.SSHUser, Signer: signer,
				KnownHosts: filepath.Join(cfg.StateDir, "linux", h.Name, "known_hosts"),
			}),
			Log: log.With("backend", "linux"), // Host adds "host" itself
		}))
	}
	return hostpool.NewPool(local, core.Caps{}, hosts, log.With("backend", "linux")), nil
}

// newMacHosts builds the macOS backend: [[macos.host]] Macs only, reached over
// SSH with macos.ssh_key_file.
func newMacHosts(cfg *config.Config, hostID string, guard core.OpGuard, log *slog.Logger) (*hostpool.Pool, error) {
	signer, _, err := winvm.EnsureKey(cfg.MacOS.SSHKeyFile)
	if err != nil {
		return nil, fmt.Errorf("mac host ssh key: %w", err)
	}
	var hosts []hostpool.Member
	for _, h := range cfg.MacOS.Hosts {
		hosts = append(hosts, tartvm.New(tartvm.Config{
			Name: h.Name, VM: h.VM, Tart: h.Tart, GuestUID: h.GuestUID, Slots: h.JobSlots(),
			Instance: cfg.Instance, Prefix: cfg.Prefix, HostID: hostID, RunnerVersion: cfg.MacOS.RunnerVersion,
			Setup: cfg.MacOS.Setup, Packages: cfg.MacOS.Packages, Guard: guard,
			Cmd: winvm.NewSSHCommander(winvm.SSHConfig{
				Addr: h.SSHAddr(), User: h.SSHUser, Signer: signer,
				KnownHosts: filepath.Join(cfg.StateDir, "macos", h.Name, "known_hosts"),
			}),
			Log:     log.With("backend", "macos"),
			Machine: h.SSHAddr(), SiblingVMs: siblingVMs(cfg.MacOS.Hosts, h),
			Disk: tartvm.DiskPolicy{
				ToolCacheMax: int64(h.ToolCacheMax), ToolCacheTarget: int64(h.ToolCacheTarget), Pinned: h.ToolCachePinned,
				MinGuestFree: int64(h.MinGuestFree), MinHostFree: int64(h.MinHostFree),
			},
		}))
	}
	return hostpool.NewPool(nil, core.Caps{OS: core.MacOS}, hosts, log.With("backend", "macos")), nil
}

// siblingVMs are the VMs of the other [[macos.host]] entries on h's Mac.
func siblingVMs(hosts []config.MacHost, h config.MacHost) []string {
	var vms []string
	for _, o := range hosts {
		if o.Name != h.Name && o.SSHAddr() == h.SSHAddr() {
			vms = append(vms, o.VM)
		}
	}
	return vms
}
