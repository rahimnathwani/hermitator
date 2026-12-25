package hostops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rahimnathwani/hermitator/internal/config"
	"github.com/rahimnathwani/hermitator/internal/guestfiles"
	"github.com/rahimnathwani/hermitator/internal/media"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/secrets"
)

// Check is one line of `hermitator doctor`. A check with Note set is
// informational and cannot fail.
type Check struct {
	Name string
	Err  error
	Hint string
	Note string
}

// Failed reports whether any check failed.
func Failed(checks []Check) bool {
	for _, c := range checks {
		if c.Err != nil {
			return true
		}
	}
	return false
}

// Doctor checks that this host can run agents. The CLI prints the result;
// /host doctor sends it to the chat.
func Doctor(ctx context.Context, cfg *config.Config) []Check {
	var out []Check
	check := func(name string, err error, hint string) {
		c := Check{Name: name, Err: err}
		if err != nil {
			c.Hint = hint
		}
		out = append(out, c)
	}
	note := func(name, detail string) { out = append(out, Check{Name: name, Note: detail}) }

	if cfg.MasterKey == "" {
		check("master key", errors.New("HERMITATOR_MASTER_KEY is not set"), "run `hermitator keygen` and put the key in the service environment")
	} else {
		_, err := secrets.ParseKey(cfg.MasterKey)
		check("master key", err, "")
	}
	_, err := os.Stat(cfg.Guest)
	check("guest binary "+cfg.Guest, err, "install hermitator-guest next to hermitator, or set HERMITATOR_GUEST")

	if cfg.Runtime == "runsc" {
		r := &sandbox.Runsc{Binary: cfg.Runsc}
		check("runsc", r.Check(ctx), "install gVisor: see deploy/install.sh")
		check("overlayfs", hasFilesystem("overlay"), "load the overlay kernel module")
		for _, tool := range []string{"ip", "bridge", "nft", "mount"} {
			_, err := exec.LookPath(tool)
			check(tool, err, "install iproute2 and nftables")
		}
		if os.Geteuid() != 0 {
			check("root", errors.New("not running as root"), "hermitator needs root to mount filesystems and manage network namespaces")
		}
	} else {
		note("runtime", "unsafe-local (no isolation)")
	}

	ready := !Failed(out)
	images := &sandbox.Images{Dir: cfg.ImagesDir()}
	if fams := images.Families(); len(fams) == 0 {
		check("base images", fmt.Errorf("none in %s", cfg.ImagesDir()), "build one with deploy/build-image.sh")
	} else {
		for _, f := range fams {
			cur, _ := images.Current(f)
			_, err := images.Resolve(cur)
			check("image "+f+" → "+cur, err, "")
		}
		// With something missing it would only fail for the same reason
		// again.
		if cfg.Runtime == "runsc" {
			if !ready || Failed(out) {
				note("sleep and wake", "not tried until the checks above pass")
			} else if err := checkSleep(ctx, cfg, images, fams[0]); errors.Is(err, errCheckRunning) {
				note("sleep and wake", err.Error())
			} else {
				check("sleep and wake", err,
					"agents may lose the programs they left running whenever they sleep. After a gVisor upgrade, go back to the version before it: GVISOR_RELEASE in deploy/install.sh")
			}
		}
	}

	w := &media.Whisper{Binary: cfg.Whisper, Model: cfg.Model}
	if w.Available() {
		check("voice transcription ("+filepath.Base(cfg.Model)+")", nil, "")
	} else {
		note("voice transcription", "disabled; install whisper-cli and a model to enable it")
	}
	return out
}

// checkSleep has a small sandbox of its own sleep and wake, on the image
// new agents get. It has no network and shares nothing with any agent.
func checkSleep(ctx context.Context, cfg *config.Config, images *sandbox.Images, family string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	name, err := images.Current(family)
	if err != nil {
		return err
	}
	img, err := images.Resolve(name)
	if err != nil {
		return err
	}
	// Beside the agents' own directories, so on the same filesystem.
	dir := filepath.Join(cfg.DataDir, "doctor")
	for _, d := range []string{dir, cfg.RunscRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	toolsDir := filepath.Join(dir, "tools")
	defer os.RemoveAll(toolsDir)
	tools, err := sandbox.InstallTools(toolsDir, cfg.Guest, guestfiles.FS)
	if err != nil {
		return err
	}
	// The runtime logs why it could not restore, and carries on.
	var log bytes.Buffer
	r := &sandbox.Runsc{Binary: cfg.Runsc, Root: cfg.RunscRoot, Platform: cfg.Platform, Network: &sandbox.Network{},
		Log: slog.New(slog.NewTextHandler(&log, nil))}
	err = sandbox.CheckSleep(ctx, r, &sandbox.Spec{
		ID: "doctor", Dir: filepath.Join(dir, "sandbox"), Image: img, MemoryMB: 512, Tools: tools,
	})
	if err != nil && log.Len() > 0 {
		err = fmt.Errorf("%w\n%s", err, strings.TrimSpace(log.String()))
	}
	return err
}

var errCheckRunning = errors.New("not tried; another check is running, so try again in a minute")

// lockDir keeps a second check, from the chat or another terminal, from
// destroying the sandbox of the first. The kernel drops the lock when the
// process ends, however it ends.
func lockDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errCheckRunning
	}
	return func() { f.Close() }, nil
}

func hasFilesystem(name string) error {
	data, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(strings.TrimPrefix(line, "nodev")) == name {
			return nil
		}
	}
	return fmt.Errorf("%s not listed in /proc/filesystems", name)
}
