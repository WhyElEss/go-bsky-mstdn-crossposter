// Command crossposter copies a Bluesky account's posts to Mastodon.
//
//	crossposter [run]        run every RUN_INTERVAL until SIGTERM/SIGINT
//	crossposter preview [-n] print what the newest feed items would become; writes nothing
//	crossposter health       exit 0 if the last cycle finished recently (Docker HEALTHCHECK)
//	crossposter version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in the scratch image

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/bsky"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/config"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/crosspost"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/httpx"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/mastodon"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/state"
)

var version = "dev"

func main() {
	cmd := "run"
	args := os.Args[1:]
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var code int
	switch cmd {
	case "run":
		code = run()
	case "preview":
		code = preview(args)
	case "health":
		code = health()
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (run, preview, health, version)\n", cmd)
		code = 2
	}
	os.Exit(code)
}

type app struct {
	cfg   *config.Config
	log   *slog.Logger
	bsky  *bsky.Client
	masto *mastodon.Client
	media *http.Client
}

func setup() (*app, error) {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return nil, err
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	api := httpx.NewClient(cfg.HTTPTimeout)
	media := httpx.NewClient(cfg.MediaTimeout)
	return &app{
		cfg: cfg, log: log,
		bsky: &bsky.Client{HTTP: api, Media: media, Service: cfg.BskyService, Identifier: cfg.BskyIdentifier,
			Password: cfg.BskyAppPassword, SessionPath: filepath.Join(cfg.DataDir, "session.json"), Log: log},
		masto: &mastodon.Client{Base: cfg.MastodonInstance, Token: cfg.MastodonToken, HTTP: api, Media: media},
		media: media,
	}, nil
}

func (a *app) fetch(ctx context.Context, u string, max int64, w io.Writer) (string, error) {
	return bsky.Download(ctx, a.media, u, max, w)
}

func run() int {
	a, err := setup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 2
	}
	tmp := filepath.Join(a.cfg.DataDir, "tmp")
	os.RemoveAll(tmp)
	st, err := state.Load(filepath.Join(a.cfg.DataDir, "state.json"))
	if err != nil {
		a.log.Error("cannot read state", "error", err)
		return 1
	}
	var m crosspost.Mastodon = a.masto
	if a.cfg.DryRun {
		m = &crosspost.DryRun{Real: a.masto, Log: a.log}
	}
	r := &crosspost.Runner{Cfg: a.cfg, B: a.bsky, M: m, Fetch: a.fetch, Store: st, Log: a.log}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	a.log.Info("starting", "version", version, "config", a.cfg.String())
	for {
		start := time.Now()
		err := r.Cycle(ctx)
		switch {
		case ctx.Err() != nil:
			a.log.Info("stopped by signal")
			return 0
		case errors.Is(err, crosspost.ErrOtherAccount):
			a.log.Error("refusing to run", "error", err)
			return 1
		case err != nil:
			a.log.Error("cycle failed", "error", err)
		default:
			a.log.Debug("cycle done", "took", time.Since(start).Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			a.log.Info("stopped by signal")
			return 0
		case <-time.After(a.cfg.RunInterval):
		}
	}
}

// previewBsky trims the feed to the newest n items.
type previewBsky struct {
	*bsky.Client
	n int
}

func (p previewBsky) AuthorFeed(ctx context.Context, actor string, limit int) ([]bsky.FeedViewPost, error) {
	f, err := p.Client.AuthorFeed(ctx, actor, limit)
	if len(f) > p.n {
		f = f[:p.n]
	}
	return f, err
}

func preview(args []string) int {
	fs := flag.NewFlagSet("preview", flag.ContinueOnError)
	n := fs.Int("n", 30, "newest feed items to show")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a, err := setup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 2
	}
	cfg := *a.cfg
	cfg.PostTimeLimit = 100 * 365 * 24 * time.Hour
	cfg.CrossDelete = false
	s := state.NewState()
	s.BaselineAt = time.Unix(1, 0).UTC() // as if every post were new
	r := &crosspost.Runner{Cfg: &cfg, B: previewBsky{a.bsky, *n}, M: &crosspost.DryRun{Real: a.masto, Log: a.log},
		Fetch: a.fetch, Store: &state.Store{S: s}, Log: a.log, NoSave: true, SkipDownloads: true}
	if err := r.Cycle(context.Background()); err != nil {
		a.log.Error("preview failed", "error", err)
		return 1
	}
	return 0
}

// health reports whether a cycle finished within 3 run intervals.
func health() int {
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/data"
	}
	interval := 5 * time.Minute
	if v := os.Getenv("RUN_INTERVAL"); v != "" {
		if d, err := config.ParseDuration(v); err == nil {
			interval = d
		}
	}
	st, err := state.Load(filepath.Join(dir, "state.json"))
	if err != nil || st.IsNew() {
		fmt.Println("unhealthy: no completed cycle yet", err)
		return 1
	}
	age := time.Since(st.S.LastCycleOK)
	if age > 3*interval+time.Minute {
		fmt.Printf("unhealthy: last completed cycle %s ago\n", age.Round(time.Second))
		return 1
	}
	fmt.Printf("ok: last completed cycle %s ago\n", age.Round(time.Second))
	return 0
}
