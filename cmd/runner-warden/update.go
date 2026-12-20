package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"golang.org/x/sys/unix"

	"github.com/orimovo/runner-warden/internal/assets"
	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

const (
	releaseRepo = config.ReleaseRepo
	maxArchive  = 200 << 20
)

func updateCmd() *cobra.Command {
	var target string
	var check, noRestart, requireSig, yes bool
	c := &cobra.Command{
		Use:   "update",
		Short: "Update runner-warden to the latest release (verifies checksum and, with cosign, the signature)",
		Long: "Downloads the release for this OS/arch, verifies it against the release's checksums.txt " +
			"(and its cosign bundle when cosign is installed), replaces this binary and the systemd " +
			"unit atomically, then restarts every configured instance. A restart drains: running jobs " +
			"keep going and are adopted by the new version.\n\n" +
			"Without root it needs no sudo: the service updates itself when asked over its control socket " +
			"(you must be in its control_group, which setup sets up), and a copy of the CLI you own, such as " +
			"~/.local/bin/runner-warden, is replaced in place.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			tag := target
			if tag == "" {
				s := clikit.Spin(ui, "looking up the latest release")
				t, err := latestTag(ctx)
				if err != nil {
					s.Stop(false, "could not look up the latest release")
					return err
				}
				s.Stop(true, "latest release is "+t)
				tag = t
			}
			want := strings.TrimPrefix(tag, "v")
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if exe, err = filepath.EvalSymlinks(exe); err != nil {
				return err
			}
			if os.Geteuid() != 0 && runtime.GOOS == "linux" {
				if cl, rep, why := service(ctx); rep != nil {
					return updateViaService(ctx, cl, rep, exe, want, requireSig, check, yes)
				} else if why != "" && !writable(exe) {
					return errors.New(why)
				}
			}
			if want == strings.TrimPrefix(version, "v") {
				fmt.Fprintf(out, "  %s runner-warden %s is up to date\n", ui.Mark("ok"), version)
				return nil
			}
			fmt.Fprintf(out, "  %s %s → %s\n", ui.Bold("Update available"), version, ui.Paint(clikit.Palette.Accent, want))
			if check {
				return nil
			}
			if !writable(exe) && os.Geteuid() != 0 {
				return fmt.Errorf("can't write %s without sudo: install the CLI for your user with the installer (it puts it in ~/.local/bin), or run sudo runner-warden update", exe)
			}
			if ui.Interactive && !yes {
				ok, err := clikit.Confirm(ui, "Install "+want+" now? Running jobs keep going.", true)
				if err != nil || !ok {
					return err
				}
			}
			bin, units, err := fetchRelease(ctx, want, requireSig, out)
			if err != nil {
				return err
			}
			if err := replaceFile(exe, bin, 0o755); err != nil {
				return fmt.Errorf("replace %s (run with sudo?): %w", exe, err)
			}
			fmt.Fprintf(out, "  %s installed %s %s\n", ui.Mark("ok"), tildeHome(exe), want)
			if os.Geteuid() != 0 {
				return nil // a user's own copy: no units, no service to restart
			}
			if runtime.GOOS == "linux" {
				if err := refreshUnits(ctx, units, out); err != nil {
					return err
				}
			}
			if noRestart || runtime.GOOS != "linux" {
				return nil
			}
			insts, _ := filepath.Glob(filepath.Join(config.EtcDir, "*", "config.toml"))
			for _, p := range insts {
				inst := filepath.Base(filepath.Dir(p))
				unit := "runner-warden@" + inst
				if err := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", unit).Run(); err != nil {
					continue
				}
				waitBeforeRestart(ctx, inst, "update to "+want, out)
				s := clikit.Spin(ui, "restarting "+unit+" (running jobs move to the new version)")
				if out2, err := exec.CommandContext(ctx, "systemctl", "restart", unit).CombinedOutput(); err != nil {
					s.Stop(false, "restart "+unit+" failed")
					return fmt.Errorf("restart %s: %w: %s", unit, err, out2)
				}
				s.Stop(true, "restarted "+unit)
			}
			return nil
		},
	}
	c.Flags().StringVar(&target, "version", "", "install this version (e.g. v0.1.1) instead of the latest")
	c.Flags().BoolVar(&check, "check", false, "only report whether an update is available")
	c.Flags().BoolVar(&noRestart, "no-restart", false, "do not restart running instances")
	c.Flags().BoolVar(&requireSig, "require-signature", false, "fail unless cosign verifies the release signature")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask before installing")
	return c
}

// service finds the running service and whether this user may talk to it.
// why explains a socket this user can't open.
func service(ctx context.Context) (cl *hookapi.Client, rep *daemon.StatusReport, why string) {
	cl, err := controlClient()
	if err != nil {
		return nil, nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var r daemon.StatusReport
	if err := cl.Status(ctx, &r); err != nil {
		if errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "permission denied") {
			return nil, nil, "the service's control socket is root-only: run `sudo runner-warden setup` once to add your user to its control group, then log in again"
		}
		return nil, nil, ""
	}
	return cl, &r, ""
}

// updateViaService asks the service to install want as root, waits for it
// to come back on that version, then updates this CLI if it is a separate
// copy this user owns.
func updateViaService(ctx context.Context, cl *hookapi.Client, rep *daemon.StatusReport, exe, want string, requireSig, check, yes bool) error {
	out := ui.Out
	svc := strings.TrimPrefix(rep.Version, "v")
	if svc == want {
		fmt.Fprintf(out, "  %s the service on %s runs %s, the latest\n", ui.Mark("ok"), rep.Instance, want)
	} else {
		fmt.Fprintf(out, "  %s %s → %s on %s\n", ui.Bold("Update available"), orUnknown(svc), ui.Paint(clikit.Palette.Accent, want), rep.Instance)
		if check {
			return nil
		}
		if ui.Interactive && !yes {
			ok, err := clikit.Confirm(ui, "Update the service on "+rep.Instance+" now? Running jobs keep going.", true)
			if err != nil || !ok {
				return err
			}
		}
		resp, err := cl.Update(ctx, hookapi.UpdateRequest{Version: "v" + want, RequireSignature: requireSig})
		if err == nil && resp.Error != "" {
			err = errors.New(resp.Error)
		}
		if err != nil {
			return fmt.Errorf("the service could not start the update: %w", err)
		}
		s := clikit.Spin(ui, "the service is downloading, verifying and restarting")
		if err := waitServiceVersion(ctx, cl, resp.Unit, want, 10*time.Minute); err != nil {
			s.Stop(false, err.Error())
			return exitCode(1)
		}
		s.Stop(true, rep.Instance+" runs "+want)
	}
	if strings.TrimPrefix(version, "v") == want || !writable(exe) || check {
		return nil
	}
	bin, _, err := fetchRelease(ctx, want, requireSig, out)
	if err != nil {
		return err
	}
	if err := replaceFile(exe, bin, 0o755); err != nil {
		return err
	}
	fmt.Fprintf(out, "  %s %s updated too\n", ui.Mark("ok"), tildeHome(exe))
	return nil
}

// waitServiceVersion polls the service until it reports want, the update
// unit fails, or the timeout passes. Calls fail while it restarts.
func waitServiceVersion(ctx context.Context, cl *hookapi.Client, unit, want string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		var r daemon.StatusReport
		err := cl.Status(c, &r)
		cancel()
		if err == nil && strings.TrimPrefix(r.Version, "v") == want {
			return nil
		}
		if unit != "" && exec.CommandContext(ctx, "systemctl", "is-failed", "--quiet", unit).Run() == nil {
			return fmt.Errorf("the update failed: journalctl -u %s shows why", unit)
		}
	}
	return fmt.Errorf("the service did not come back on %s within %s", want, timeout)
}

func orUnknown(s string) string {
	if s == "" {
		return "an older release"
	}
	return s
}

// writable reports whether this user can replace exe: write access to its
// folder (for the rename) and to the file.
func writable(exe string) bool {
	return unix.Access(filepath.Dir(exe), unix.W_OK) == nil && unix.Access(exe, unix.W_OK) == nil
}

var httpClient = &http.Client{Timeout: 5 * time.Minute}

func latestTag(ctx context.Context) (string, error) {
	b, err := get(ctx, "https://api.github.com/repos/"+releaseRepo+"/releases/latest", 1<<20)
	if err != nil {
		return "", err
	}
	var r struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.TagName == "" {
		return "", errors.New("could not read the latest release")
	}
	return r.TagName, nil
}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// download is get with a progress bar sized from Content-Length.
func download(ctx context.Context, url string, limit int64, label string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	if resp.ContentLength <= 0 {
		return io.ReadAll(io.LimitReader(resp.Body, limit))
	}
	bar := clikit.NewBar(ui, label, resp.ContentLength, true)
	var buf bytes.Buffer
	if _, err := io.Copy(io.MultiWriter(&buf, bar.Writer()), io.LimitReader(resp.Body, limit)); err != nil {
		bar.Fail(err.Error())
		return nil, err
	}
	bar.Done(clikit.Size(int64(buf.Len())))
	return buf.Bytes(), nil
}

// refreshUnits writes the release's systemd units that differ from the
// installed ones. Enablement is left alone: setup decides that.
func refreshUnits(ctx context.Context, units map[string][]byte, out io.Writer) error {
	changed := false
	for name, content := range units {
		p := filepath.Join(systemdDir, name)
		if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, content) { //nolint:gosec // names are assets.Units keys
			continue
		}
		if err := replaceFile(p, content, 0o644); err != nil {
			return err
		}
		changed = true
		fmt.Fprintf(out, "  %s updated systemd unit %s\n", ui.Mark("ok"), name)
	}
	if changed {
		_ = exec.CommandContext(ctx, "systemctl", "daemon-reload").Run()
	}
	return nil
}

// fetchRelease downloads and verifies the archive for this platform and
// returns the binary and the systemd units it ships, keyed by file name.
func fetchRelease(ctx context.Context, ver string, requireSig bool, out io.Writer) (bin []byte, units map[string][]byte, err error) {
	name := fmt.Sprintf("runner-warden_%s_%s_%s.tar.gz", ver, runtime.GOOS, runtime.GOARCH)
	base := fmt.Sprintf("https://github.com/%s/releases/download/v%s/", releaseRepo, ver)
	sums, err := get(ctx, base+"checksums.txt", 1<<20)
	if err != nil {
		return nil, nil, err
	}
	if err := verifySignature(ctx, base, sums, requireSig, out); err != nil {
		return nil, nil, err
	}
	wantSum := ""
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[1] == name {
			wantSum = f[0]
		}
	}
	if wantSum == "" {
		return nil, nil, fmt.Errorf("no checksum for %s (unsupported platform?)", name)
	}
	archive, err := download(ctx, base+name, maxArchive, "Download")
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != wantSum {
		return nil, nil, errors.New("checksum mismatch")
	}
	fmt.Fprintf(out, "  %s checksum verified\n", ui.Mark("ok"))
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		name := filepath.ToSlash(h.Name)
		switch {
		case name == "runner-warden":
			if bin, err = io.ReadAll(io.LimitReader(tr, maxArchive)); err != nil {
				return nil, nil, err
			}
		case h.Typeflag == tar.TypeReg:
			// Only units this binary knows: the key comes from assets, never
			// from the archive, so nothing can be written elsewhere.
			for known := range assets.Units {
				if name != "packaging/systemd/"+known {
					continue
				}
				b, err := io.ReadAll(io.LimitReader(tr, 1<<20))
				if err != nil {
					return nil, nil, err
				}
				if units == nil {
					units = map[string][]byte{}
				}
				units[known] = b
			}
		}
	}
	if len(bin) == 0 {
		return nil, nil, errors.New("binary not found in the release archive")
	}
	return bin, units, nil
}

// verifySignature checks checksums.txt against its keyless cosign bundle when
// cosign is installed (or required).
func verifySignature(ctx context.Context, base string, sums []byte, require bool, out io.Writer) error {
	cosign, err := exec.LookPath("cosign")
	if err != nil {
		if require {
			return errors.New("cosign not installed and --require-signature set")
		}
		fmt.Fprintf(out, "  %s cosign not installed: checksum verified, signature not checked\n", ui.Mark("warn"))
		return nil
	}
	bundle, err := get(ctx, base+"checksums.txt.sigstore.json", 1<<20)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "runner-warden-update-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sumsPath, bundlePath := filepath.Join(dir, "checksums.txt"), filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(sumsPath, sums, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(bundlePath, bundle, 0o600); err != nil {
		return err
	}
	c := exec.CommandContext(ctx, cosign, "verify-blob", "--bundle", bundlePath, //nolint:gosec // fixed binary from PATH, our own temp files
		"--certificate-identity-regexp", `^https://github.com/`+releaseRepo+`/\.github/workflows/release\.yml@refs/tags/v`,
		"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", sumsPath)
	if b, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("signature verification failed: %s", strings.TrimSpace(string(b)))
	}
	fmt.Fprintf(out, "  %s signature verified\n", ui.Mark("ok"))
	return nil
}

// replaceFile writes next to dst and renames over it, so a running binary
// keeps its old inode and nothing sees a half-written file.
func replaceFile(dst string, data []byte, mode os.FileMode) error {
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
