package main

import (
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/minz1/mediafixer/internal/mediaagent"
)

const (
	agentReadHeaderTimeout = 10 * time.Second
	// agentWriteTimeout bounds a single request's total service time. Longer
	// than the read-header timeout because a dd-test legitimately reads up to
	// 100 MiB, but bounded: with no write timeout at all, a handler blocked on
	// a hung FUSE mount held its connection and goroutine indefinitely.
	agentWriteTimeout = 4 * time.Minute
	agentIdleTimeout  = 2 * time.Minute
)

type mountsFlag []string

func (f *mountsFlag) String() string     { return "" }
func (f *mountsFlag) Set(v string) error { *f = append(*f, v); return nil }

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":9191", "listen address")
	apiKey := flag.String("api-key", "", "bearer token clients must present")
	probeUser := flag.String("probe-user", "jellyfin", "unprivileged user that runs ffprobe for POST /probe")
	jellyfinLogDir := flag.String(
		"jellyfin-log-dir",
		"/var/log/jellyfin",
		"directory containing Jellyfin FFmpeg.Transcode-*.log files",
	)
	var mounts mountsFlag
	flag.Var(
		&mounts,
		"disk-mount",
		"mount point to include in GET /disk (repeatable; defaults to built-in list if omitted)",
	)
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	if *apiKey == "" {
		if v := os.Getenv("MEDIA_AGENT_API_KEY"); v != "" {
			*apiKey = v
		} else {
			log.Error("--api-key or MEDIA_AGENT_API_KEY is required")
			return errors.New("api key required")
		}
	}

	ops := mediaagent.NewRealOps([]string(mounts))
	ops.ProbeUser = *probeUser
	ops.JellyfinLogDir = *jellyfinLogDir
	h := mediaagent.NewHandler(ops, *apiKey, log)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           h,
		ReadHeaderTimeout: agentReadHeaderTimeout,
		WriteTimeout:      agentWriteTimeout,
		IdleTimeout:       agentIdleTimeout,
	}

	log.Info("media-agent listening", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server stopped", "error", err)
		return err
	}
	return nil
}
