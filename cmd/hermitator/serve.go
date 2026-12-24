package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing/fstest"
	"time"

	"github.com/rahimnathwani/hermitator/internal/egress"
	"github.com/rahimnathwani/hermitator/internal/login"
	"github.com/rahimnathwani/hermitator/internal/vault"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/config"
	"github.com/rahimnathwani/hermitator/internal/gateway"
	"github.com/rahimnathwani/hermitator/internal/guestfiles"
	"github.com/rahimnathwani/hermitator/internal/hostops"
	"github.com/rahimnathwani/hermitator/internal/imageupdate"
	"github.com/rahimnathwani/hermitator/internal/media"
	"github.com/rahimnathwani/hermitator/internal/orchestrator"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/secrets"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/web"
)

func logger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func serve() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logger(cfg.LogLevel)
	slog.SetDefault(log)
	key, box, err := masterKey(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	for _, d := range []string{cfg.DataDir, cfg.AgentsDir(), cfg.ImagesDir(), cfg.ToolsDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()

	ca, tools, err := installTools(cfg)
	if err != nil {
		return err
	}
	rt, err := newRuntime(ctx, cfg, st, log)
	if err != nil {
		return err
	}
	// Only gVisor sandboxes are on a network the proxy can sit in.
	var egressKey []byte
	if cfg.Runtime == "runsc" {
		egressKey = derive(key, "egress placeholders")
	}

	images := &sandbox.Images{Dir: cfg.ImagesDir()}
	if len(images.Families()) == 0 {
		log.Warn("no base images found; build one with deploy/build-image.sh", "dir", cfg.ImagesDir())
	}

	vlt := vault.New(st, box, egressKey, cfg.PublicURL, log)
	// Before any agent runs, so none starts a turn on the provider it leaves.
	if err := vlt.AdoptCoralBricks(ctx); err != nil {
		log.Warn("moving Coral Bricks providers to the built-in one", "err", err)
	}
	mgr := orchestrator.New(orchestrator.Config{
		AgentsDir:       cfg.AgentsDir(),
		Images:          images,
		Tools:           tools,
		Subnet:          cfg.Subnet,
		PublicURL:       cfg.PublicURL,
		PreviewDomain:   cfg.Preview,
		PreviewKey:      derive(key, "preview links"),
		PreviewLoopback: cfg.Runtime == "unsafe-local",
		StateDir:        cfg.DataDir,
		AgentDiskLimit:  cfg.AgentDisk,
		DiskReserve:     cfg.DiskReserve,
	}, st, vlt, rt, log)
	if egressKey != nil {
		closeProxy, err := serveEgress(ctx, cfg, ca, vlt.EgressSecrets, log)
		if err != nil {
			return err
		}
		defer closeProxy()
	}
	addVoice(mgr, cfg, log)

	gw, err := gateway.Open(ctx, cfg.WhatsAppDB(), st, log)
	if err != nil {
		return err
	}
	gw.SetHandler(mgr.HandleMessage)
	gw.SetKeys(vlt)
	mgr.SetMessenger(gw)

	updater := startUpdater(ctx, cfg, images, st, mgr.NotifyOperators, log)
	// /host restart ends the process with an error, so systemd's
	// Restart=on-failure starts it again.
	restart := make(chan struct{})
	var restartOnce sync.Once
	mgr.SetHost(hostOps(cfg, st, gw, updater, func() { restartOnce.Do(func() { close(restart) }) }))

	if err := mgr.Start(ctx); err != nil {
		return err
	}
	logins := login.New(ctx, login.Config{Vault: vlt, Store: st, Lender: mgr, Notify: mgr.NotifyUser, PublicURL: cfg.PublicURL, Log: log})
	go logins.WatchExpiry()
	if err := gw.Start(ctx); err != nil {
		return err
	}
	go pruneSessions(ctx, st)
	go catalog.WatchCoralBricks(ctx, log)

	srv := &web.Server{Store: st, Agents: mgr, Vault: vlt, Logins: logins, Gateway: gw, Images: images, Log: log, PublicURL: cfg.PublicURL, PreviewDomain: cfg.Preview, Version: version}
	err = listen(ctx, cfg, srv, restart, stop, log)
	gw.Close()
	return err
}

// installTools installs the guest tools bundle new boots mount, with the
// egress proxy's CA in it, so sandboxes booted from now on trust the
// proxy. The CA is created once and kept.
func installTools(cfg *config.Config) (*egress.CA, string, error) {
	ca, err := egress.LoadCA(cfg.DataDir)
	if err != nil {
		return nil, "", fmt.Errorf("egress CA: %w", err)
	}
	toolFiles, err := withTrust(guestfiles.FS, ca.PEM)
	if err != nil {
		return nil, "", err
	}
	tools, err := sandbox.InstallTools(cfg.ToolsDir(), cfg.Guest, toolFiles)
	if err != nil {
		return nil, "", fmt.Errorf("install guest tools from %s: %w", cfg.Guest, err)
	}
	return ca, tools, nil
}

// masterKey reads the master key, which derives every other key, and the
// box it opens users' secrets with.
func masterKey(cfg *config.Config) ([]byte, *secrets.Box, error) {
	if cfg.MasterKey == "" {
		return nil, nil, errors.New("HERMITATOR_MASTER_KEY is not set; generate one with `hermitator keygen`")
	}
	key, err := secrets.ParseKey(cfg.MasterKey)
	if err != nil {
		return nil, nil, err
	}
	box, err := secrets.New(key)
	if err != nil {
		return nil, nil, err
	}
	return key, box, nil
}

// newRuntime sets up the sandbox runtime cfg names: gVisor with its
// network and shared limits, or the unsandboxed one for development.
func newRuntime(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger) (sandbox.Runtime, error) {
	switch cfg.Runtime {
	case "runsc":
		network := &sandbox.Network{Bridge: cfg.Bridge, Subnet: cfg.Subnet, EgressPort: egressPort}
		peers, err := knownPeers(ctx, st)
		if err != nil {
			return nil, err
		}
		if err := network.Setup(ctx, peers...); err != nil {
			return nil, fmt.Errorf("network: %w", err)
		}
		if total, err := sandbox.MemTotal(); err != nil {
			log.Warn("agents' shared limits not set", "err", err)
		} else if limit, err := sandbox.LimitAll("/sys/fs/cgroup", total); err != nil {
			log.Warn("agents' shared limits not set", "err", err)
		} else {
			log.Info("all agents together", "memory_max_gib", limit>>30, "cpu_weight", "half of the host's")
		}
		runsc := &sandbox.Runsc{Binary: cfg.Runsc, Root: cfg.RunscRoot, Platform: cfg.Platform, Network: network, Log: log}
		if err := runsc.Check(ctx); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(cfg.RunscRoot, 0o700); err != nil {
			return nil, err
		}
		return runsc, nil
	case "unsafe-local":
		log.Warn("HERMITATOR_RUNTIME=unsafe-local: agents run directly on this machine with no isolation")
		ensureLocalImage(cfg.ImagesDir())
		return &sandbox.Local{Log: log}, nil
	}
	return nil, fmt.Errorf("unknown runtime %q", cfg.Runtime)
}

// serveEgress runs the egress proxy on the bridge's gateway address,
// where agents' HTTPS is sent; close stops it listening.
func serveEgress(ctx context.Context, cfg *config.Config, ca *egress.CA, resolve func(context.Context, netip.Addr) ([]egress.Secret, bool), log *slog.Logger) (close func() error, err error) {
	gateway := netip.PrefixFrom(cfg.Subnet.Masked().Addr().Next(), 0).Addr()
	l, err := net.Listen("tcp", netip.AddrPortFrom(gateway, egressPort).String())
	if err != nil {
		return nil, fmt.Errorf("egress proxy: %w", err)
	}
	proxy := &egress.Proxy{CA: ca, Resolve: resolve, Log: log}
	go proxy.ServeTransparent(ctx, l)
	return l.Close, nil
}

// addVoice gives the manager speech to text and text to speech, where
// their programs and models are installed.
func addVoice(mgr *orchestrator.Manager, cfg *config.Config, log *slog.Logger) {
	whisper := &media.Whisper{Binary: cfg.Whisper, Model: cfg.Model}
	if whisper.Available() {
		mgr.SetTranscriber(whisper)
	} else {
		log.Info("voice notes will not be transcribed (whisper-cli or model not found)", "model", cfg.Model)
	}
	piper := &media.Piper{Binary: cfg.Piper, Voice: cfg.Voice}
	if piper.Available() {
		mgr.SetSpeaker(piper)
	} else {
		log.Info("agents cannot answer in voice (piper or voice not found)", "voice", cfg.Voice)
	}
}

// startUpdater starts looking for new agent images, when cfg asks for
// it and the host can build them. It returns nil when updates are off.
func startUpdater(ctx context.Context, cfg *config.Config, images *sandbox.Images, st *store.Store, notify func(context.Context, string), log *slog.Logger) *imageupdate.Updater {
	if !cfg.ImageUpdates {
		return nil
	}
	updater := &imageupdate.Updater{
		Images:  images,
		Source:  cfg.Source,
		DataDir: cfg.DataDir,
		Binary:  self(),
		Keep:    1,
		Log:     log,
		Notify:  notify,
		InUse: func(ctx context.Context) (map[string]bool, error) {
			agents, err := st.Agents(ctx, "")
			if err != nil {
				return nil, err
			}
			used := map[string]bool{}
			for _, a := range agents {
				used[a.Image] = true
			}
			return used, nil
		},
	}
	if err := updater.Available(); err != nil {
		log.Info("agent image updates off", "why", err)
	} else {
		go updater.Loop(ctx)
	}
	return updater
}

// hostOps is what /host does on this machine; exit ends the process for
// systemd to restart.
func hostOps(cfg *config.Config, st *store.Store, gw *gateway.Gateway, updater *imageupdate.Updater, exit func()) *hostops.Host {
	return &hostops.Host{
		Build:     version,
		Config:    cfg,
		Started:   time.Now(),
		Exit:      exit,
		Connected: gw.Connected,
		Updater:   updater,
		Accounts: func(ctx context.Context) []string {
			accounts, _ := st.Accounts(ctx, "")
			ids := make([]string, len(accounts))
			for i, a := range accounts {
				ids[i] = a.ID
			}
			return ids
		},
	}
}

// pruneSessions deletes expired panel sessions hourly.
func pruneSessions(ctx context.Context, st *store.Store) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st.PruneSessions(ctx)
		}
	}
}

// listen serves the panel until ctx ends or /host restart asks, and
// returns errRestart for the latter.
func listen(ctx context.Context, cfg *config.Config, srv *web.Server, restart <-chan struct{}, stop func(), log *slog.Logger) error {
	handler, err := srv.Handler()
	if err != nil {
		return err
	}
	httpServer := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	var exitErr error
	go func() {
		log.Info("hermitator listening", "addr", cfg.Listen, "url", cfg.PublicURL, "version", version, "runtime", cfg.Runtime)
		errc <- httpServer.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	case <-restart:
		exitErr = errRestart
		stop()
	}
	log.Info("shutting down; running sandboxes keep running")
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpServer.Shutdown(shutdown)
	return exitErr
}

// errRestart ends the process when /host restart asks; the exit status
// is what makes systemd start it again.
var errRestart = errors.New("restarting, as /host restart asked")

// ensureLocalImage gives the unsandboxed runtime an (empty) image to pin,
// since it runs agents on the host filesystem.
func ensureLocalImage(dir string) {
	if _, err := os.Lstat(filepath.Join(dir, "universal")); err == nil {
		return
	}
	os.MkdirAll(filepath.Join(dir, "universal-local", "rootfs", "bin"), 0o755)
	os.Symlink("universal-local", filepath.Join(dir, "universal"))
}

// egressPort is where the egress proxy listens on the bridge's gateway.
const egressPort = 3129

// knownPeers lists every agent's address, for the network's rules, and
// whether its owner routes it through the egress proxy.
func knownPeers(ctx context.Context, st *store.Store) ([]sandbox.Peer, error) {
	agents, err := st.Agents(ctx, "")
	if err != nil {
		return nil, err
	}
	egressOn := map[string]bool{}
	var peers []sandbox.Peer
	for _, a := range agents {
		ip, err := netip.ParseAddr(a.IP)
		if err != nil {
			continue
		}
		on, seen := egressOn[a.UserID]
		if !seen {
			if u, err := st.User(ctx, a.UserID); err == nil {
				on = u.Egress
			}
			egressOn[a.UserID] = on
		}
		peers = append(peers, sandbox.Peer{ID: a.ID, IP: ip, Egress: on})
	}
	return peers, nil
}

// withTrust adds the egress CA, and a bundle of the host's roots plus the
// CA, to the files the tools bundle carries.
func withTrust(files fs.FS, caPEM []byte) (fs.FS, error) {
	out := fstest.MapFS{}
	err := fs.WalkDir(files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(files, path)
		out[path] = &fstest.MapFile{Data: b, Mode: 0o644}
		return err
	})
	if err != nil {
		return nil, err
	}
	out[sandbox.EgressCAFile] = &fstest.MapFile{Data: caPEM, Mode: 0o644}
	for _, roots := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/cert.pem", "/etc/pki/tls/certs/ca-bundle.crt"} {
		if b, err := os.ReadFile(roots); err == nil {
			out[sandbox.CABundleFile] = &fstest.MapFile{Data: append(append(b, '\n'), caPEM...), Mode: 0o644}
			break
		}
	}
	return out, nil
}

// derive makes a key for one purpose from the master key.
func derive(key []byte, purpose string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(purpose))
	return mac.Sum(nil)
}
