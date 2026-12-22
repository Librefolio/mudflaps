// Command mudflaps runs a standalone, stateful local emulator of the Fly.io
// Machines API ("flaps"). Point a Machines-API client at it by setting
// FLY_FLAPS_BASE_URL to the address it listens on (default http://localhost:4280).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/backend/docker"
	"github.com/intentius/mudflaps/internal/proxy"
	"github.com/intentius/mudflaps/internal/server"
)

// version is stamped at build time via -ldflags "-X main.version=...".
var version = "dev"

// defaultAddr echoes Fly's internal flaps address (_api.internal:4280).
const defaultAddr = ":4280"

func main() {
	if err := run(); err != nil {
		slog.Error("mudflaps exited with error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", envOr("MUDFLAPS_ADDR", defaultAddr), "address to listen on (host:port)")
	backendName := flag.String("backend", envOr("MUDFLAPS_BACKEND", backend.Memory),
		"machine backend: "+strings.Join(server.BackendNames(), ", "))
	updatePromoteDelay := flag.Duration("update-promote-delay", envDuration("MUDFLAPS_UPDATE_PROMOTE_DELAY", 0),
		"a machine update takes effect this long after it is accepted, as on Fly (0: within the request)")
	dockerDefaults := docker.DefaultConfig()
	dockerHost := flag.String("docker-host", envOr("MUDFLAPS_DOCKER_HOST", dockerDefaults.Host),
		"docker backend: Docker Engine endpoint (unix://, tcp:// or http://)")
	dockerPrefix := flag.String("docker-prefix", envOr("MUDFLAPS_DOCKER_PREFIX", dockerDefaults.Prefix),
		"docker backend: prefix of every network, container and volume name")
	dockerNamespace := flag.String("docker-namespace", envOr("MUDFLAPS_DOCKER_NAMESPACE", dockerDefaults.Namespace),
		"docker backend: namespace label; only resources carrying it are touched")
	dockerPlatform := flag.String("docker-platform", envOr("MUDFLAPS_DOCKER_PLATFORM", dockerDefaults.Platform),
		"docker backend: platform images are pulled and run for (os/arch)")
	dockerClean := flag.Bool("docker-clean", envBool("MUDFLAPS_DOCKER_CLEAN"),
		"docker backend: remove the namespace's leftover resources at startup instead of refusing to start")
	dockerCleanOnExit := flag.Bool("docker-clean-on-exit", envBool("MUDFLAPS_DOCKER_CLEAN_ON_EXIT"),
		"docker backend: remove all of the namespace's resources when mudflaps stops")
	dockerSelf := flag.String("docker-self", os.Getenv("MUDFLAPS_DOCKER_SELF"),
		"docker backend: the container mudflaps runs in (ID or name); detected when empty")
	dockerPingInterval := flag.Duration("docker-ping-interval", envDuration("MUDFLAPS_DOCKER_PING_INTERVAL", dockerDefaults.PingInterval),
		"docker backend: how often the daemon is pinged")
	dockerPingFailures := flag.Int("docker-ping-failures", envInt("MUDFLAPS_DOCKER_PING_FAILURES", dockerDefaults.PingFailures),
		"docker backend: failed pings in a row before every host is reported unreachable")
	dockerHelperImage := flag.String("docker-helper-image", os.Getenv("MUDFLAPS_DOCKER_HELPER_IMAGE"),
		"docker backend: image (present on the daemon, never pulled) that copies a volume's data for snapshots when no machine has run on it")
	dockerShared := flag.String("docker-shared-containers", os.Getenv("MUDFLAPS_DOCKER_SHARED_CONTAINERS"),
		"docker backend: containers that join every app's network, as name[:alias],… (say, a mail server for the machines)")
	dockerLabels := flag.String("docker-labels", os.Getenv("MUDFLAPS_DOCKER_LABELS"),
		"docker backend: extra labels on every container, network and volume, as key=value,…")
	snapshotDelay := flag.Duration("snapshot-delay", envDuration("MUDFLAPS_SNAPSHOT_DELAY", 0),
		"a volume snapshot is listed waiting, then running, and created this long after it is requested, as on Fly (0: created at once)")
	dataDir := flag.String("data-dir", os.Getenv("MUDFLAPS_DATA_DIR"),
		"docker backend: directory for mudflaps' files — /.fly/api sockets, snapshots (in a container: where MUDFLAPS_DATA_VOLUME is mounted)")
	dataVolume := flag.String("data-volume", os.Getenv("MUDFLAPS_DATA_VOLUME"),
		"docker backend: named volume holding the data directory, when mudflaps runs in a container")
	volumeDestroyDelay := flag.Duration("volume-destroy-delay", envDuration("MUDFLAPS_VOLUME_DESTROY_DELAY", 0),
		"a deleted volume reads waiting_for_detach this long, then pending_destroy for a day, as on Fly (0: gone at once)")
	proxyAddr := flag.String("proxy-addr", os.Getenv("MUDFLAPS_PROXY_ADDR"),
		"Fly Proxy: address to listen on (host:port); off when empty")
	proxyDomain := flag.String("proxy-domain", envOr("MUDFLAPS_PROXY_DOMAIN", proxy.DefaultDomain),
		"Fly Proxy: app <name> answers on <name>.<domain>")
	proxyRefusedRetry := flag.Duration("proxy-refused-retry", envDuration("MUDFLAPS_PROXY_REFUSED_RETRY", 0),
		"proxy: a machine that refuses the connection is tried again this long before the 502, as on Fly (0: 502 at once)")
	proxyIdle := flag.Duration("proxy-idle", envDuration("MUDFLAPS_PROXY_IDLE", proxy.DefaultIdle),
		"Fly Proxy: autostop period; machines without traffic for this long are stopped or suspended")
	certIssueDelay := flag.String("certificate-issue-delay", os.Getenv("MUDFLAPS_CERTIFICATE_ISSUE_DELAY"),
		"ACME certificates are issued this long after they are requested (a duration; 0s: at once); unset, they stay pending")
	createdSettle := flag.String("created-settle-delay", os.Getenv("MUDFLAPS_CREATED_SETTLE_DELAY"),
		"a machine created with skip_launch moves to stopped this long after its creation, and cannot be started before (a duration; 0s: at once); unset, it stays created")
	secretsRate := flag.Float64("secrets-version-rate", envFloat("MUDFLAPS_SECRETS_VERSION_RATE", 0),
		"the secrets version, common to all apps, grows by this many a second on its own, as on Fly, and an update that asks for a version ahead waits for it (0: only when secrets change)")
	secretsWait := flag.Duration("secrets-wait", envDuration("MUDFLAPS_SECRETS_WAIT", 0),
		"a read of the secrets that asks for a min_version not reached yet is held this long before the 500, as on Fly (0: 500 at once)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if *showVersion {
		logger.Info("mudflaps", "version", version)
		return nil
	}

	shared, err := docker.ParseSharedContainers(*dockerShared)
	if err != nil {
		return err
	}
	labels, err := docker.ParseLabels(*dockerLabels)
	if err != nil {
		return err
	}
	var issueDelay *time.Duration
	if *certIssueDelay != "" {
		d, err := time.ParseDuration(*certIssueDelay)
		if err != nil {
			return fmt.Errorf("certificate issue delay: %w", err)
		}
		issueDelay = &d
	}
	var settleDelay *time.Duration
	if *createdSettle != "" {
		d, err := time.ParseDuration(*createdSettle)
		if err != nil {
			return fmt.Errorf("created settle delay: %w", err)
		}
		settleDelay = &d
	}
	srv, err := server.Open(server.Options{
		SnapshotDelay: *snapshotDelay,

		Version: version,
		Logger:  logger,
		Backend: *backendName,

		UpdatePromoteDelay: *updatePromoteDelay,

		Docker: docker.Config{
			Host:      *dockerHost,
			Prefix:    *dockerPrefix,
			Namespace: *dockerNamespace,
			Platform:  *dockerPlatform,
			Clean:     *dockerClean,

			CleanOnExit:  *dockerCleanOnExit,
			Self:         *dockerSelf,
			DataDir:      *dataDir,
			DataVolume:   *dataVolume,
			PingInterval: *dockerPingInterval,
			PingFailures: *dockerPingFailures,
			HelperImage:  *dockerHelperImage,

			SharedContainers: shared,
			Labels:           labels,
		},
		Proxy: proxy.Config{Addr: *proxyAddr, Domain: *proxyDomain, Idle: *proxyIdle, RefusedRetry: *proxyRefusedRetry},

		VolumeDestroyDelay: *volumeDestroyDelay,

		CertificateIssueDelay: issueDelay,
		CreatedSettleDelay:    settleDelay,

		SecretsVersionRate: *secretsRate,
		SecretsWait:        *secretsWait,
	})
	if err != nil {
		return err
	}

	// A cancellable base context is handed to every request. Cancelling it on
	// shutdown unblocks in-flight long-polls (/wait), so Shutdown drains
	// promptly instead of waiting out their timeouts.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	proxyDone := make(chan struct{})
	close(proxyDone)
	if p := srv.Proxy(); p != nil {
		ln, err := net.Listen("tcp", *proxyAddr)
		if err != nil {
			_ = srv.Close()
			return fmt.Errorf("proxy: %w", err)
		}
		logger.Info("fly proxy listening", "addr", *proxyAddr, "domain", p.Domain())
		proxyDone = make(chan struct{})
		go func() {
			defer close(proxyDone)
			if err := p.Serve(baseCtx, ln); err != nil {
				logger.Error("fly proxy stopped", "err", err)
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("mudflaps listening",
			"addr", *addr,
			"version", version,
			"backend", *backendName,
			"hint", "set FLY_FLAPS_BASE_URL=http://localhost"+portHint(*addr))
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining connections")
	}

	// Unblock in-flight long-polls before draining so shutdown doesn't wait out
	// their timeouts.
	cancelBase()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return err
	}
	<-proxyDone
	if err := srv.Close(); err != nil {
		return err
	}
	logger.Info("mudflaps stopped cleanly")
	return nil
}

// envBool reads a boolean environment variable ("1", "true", …); unset or
// unparsable is false.
func envBool(key string) bool {
	v, err := strconv.ParseBool(os.Getenv(key))
	return err == nil && v
}

// envDuration reads a duration environment variable ("90s", "5m"); unset or
// unparsable is fallback.
func envDuration(key string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return fallback
}

// envFloat returns the positive number in the environment variable key; unset
// or unparsable is fallback.
func envFloat(key string, fallback float64) float64 {
	if f, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil && f > 0 {
		return f
	}
	return fallback
}

// envInt returns the positive integer in the environment variable key; unset
// or unparsable is fallback.
func envInt(key string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n > 0 {
		return n
	}
	return fallback
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// portHint renders the ":4280" style suffix for the FLY_FLAPS_BASE_URL hint.
func portHint(addr string) string {
	if len(addr) > 0 && addr[0] == ':' {
		return addr
	}
	if i := lastColon(addr); i >= 0 {
		return addr[i:]
	}
	return ":4280"
}

func lastColon(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			return i
		}
	}
	return -1
}
