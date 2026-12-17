package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"os"
	"time"

	"mcp-discord-roleplay/internal/config"
	"mcp-discord-roleplay/internal/discord"
	"mcp-discord-roleplay/internal/router"
	"mcp-discord-roleplay/internal/tools"
)

// reloader watches the routing file and swaps what it describes into the running
// process. The reason it exists is the way this server is actually worked on: one
// agent keeps talking while the channel map behind it gets rewired, and a restart
// to move an alias would cut off the conversation in the middle.
//
// What may change live is what a caller reads per call: the whole routing table
// (targets, aliases, agents' read/write/bots/webhooks, the global gates) plus the
// numbers in routing.json's "settings" block. What may not is anything built once
// at startup — the MCP tool list and its prefix, the transport, the token, the
// per-agent queue capacity, the send limiter, the media fetcher with its
// directories and caps, the gateway intents, the log level and destination. Those
// stay flags, and the watcher says so in the log the first time it reloads.
//
// One limit is structural rather than a choice: the queues are built from the agent
// list at startup, so a reload can move an existing agent between channels but
// cannot give a brand new agent a queue. That case is warned about, not silently
// half-applied.
//
// A file that stops parsing is the interesting failure: the table in force stays
// exactly where it was, so a half-saved JSON file cannot take the agent's channels
// away. The error is logged once per content change (the digest is remembered even
// when the parse fails), which is what keeps a broken file from shouting every tick.
type reloader struct {
	cfg   *config.Config
	path  string
	every time.Duration
	rt    *router.Router
	deps  *tools.Deps
	dc    *discord.Client
	log   *slog.Logger

	seen []byte // digest of the contents we last acted on
}

func newReloader(cfg *config.Config, rt *router.Router, deps *tools.Deps, dc *discord.Client, log *slog.Logger) *reloader {
	if log == nil {
		log = slog.Default()
	}
	return &reloader{
		cfg:   cfg,
		path:  cfg.RoutingFile,
		every: cfg.RoutingReload,
		rt:    rt,
		deps:  deps,
		dc:    dc,
		log:   log,
	}
}

// run is the watcher loop: it returns with the process context or as soon as
// shutdown begins, and does not run at all when the interval is off.
func (r *reloader) run(ctx context.Context, stopping <-chan struct{}) {
	if r == nil || r.every <= 0 || r.path == "" {
		return
	}
	// Seed with the file as it was when we started, so the first tick reports a
	// change only when somebody really did edit it.
	if sum, err := r.fingerprint(); err == nil {
		r.seen = sum
	}
	tick := time.NewTicker(r.every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopping:
			return
		case <-tick.C:
			r.check()
		}
	}
}

// fingerprint hashes the file's contents. The digest rather than the mtime decides,
// because an editor that re-saves the same text must not count as a change, and a
// file replaced by `cp` or a deploy can keep an older mtime than the one we saw.
func (r *reloader) fingerprint() ([]byte, error) {
	b, err := os.ReadFile(r.path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// check reloads once. It is a separate method so a test can drive it without a
// timer, and so a panic in parsing cannot take the loop down with it.
func (r *reloader) check() {
	sum, err := r.fingerprint()
	if err != nil {
		if os.IsNotExist(err) {
			// Deleted under us — an editor writing a new file through a temp name, or
			// a deploy that has not put it back yet. The table we have is still the
			// best answer, and the next appearance of the file must count as a change,
			// hence the cleared digest rather than a complaint every tick.
			if r.seen != nil {
				r.log.Warn("routing file gone; keeping the table in force", "path", r.path)
			}
			r.seen = nil
			return
		}
		r.log.Warn("routing file unreadable; keeping the table in force", "path", r.path, "err", err)
		return
	}
	if bytes.Equal(sum, r.seen) {
		return
	}
	r.seen = sum

	nr, err := config.LoadRouting(r.path)
	if err != nil {
		r.log.Error("routing reload failed; keeping the previous table", "path", r.path, "err", err)
		return
	}
	// Build from a COPY of the startup configuration: the flags still decide
	// everything the file does not speak about, and writing the new routing onto the
	// shared Config would race with whatever is reading it.
	c2 := *r.cfg
	c2.Routing = nr
	nrt, err := router.New(&c2)
	if err != nil {
		r.log.Error("routing reload rejected; keeping the previous table", "path", r.path, "err", err)
		return
	}

	var was config.Tuning
	if r.deps != nil {
		was = r.deps.Tune()
	}
	old := r.rt
	r.rt = nrt
	if r.deps != nil {
		r.deps.SetRouter(nrt)
		r.deps.SetTuning(c2.Tuning(nr.Settings))
	}
	if r.dc != nil {
		r.dc.SetRouter(nrt)
	}

	now := config.Tuning{}
	if r.deps != nil {
		now = r.deps.Tune()
	}
	r.log.Info("routing reloaded",
		"path", r.path,
		"targets", len(nr.Targets), "agents", len(nr.Agents),
		"settle_ms", now.PollSettleMS, "poll_bytes", now.PollMaxBytes,
		"reply_bytes", now.ReplyMaxBytes, "history_bytes", now.HistoryMaxBytes,
		"channels_bytes", now.ChannelsMaxBytes,
		"settings_changed", was != now)

	if old != nil && !sameStrings(old.AgentIDs(), nrt.AgentIDs()) {
		// The one reload that is only half a reload, said out loud rather than left
		// for somebody to notice as a persona that stops answering.
		r.log.Warn("routing reload changed the agent list; one queue per agent is built at startup, so restart to add or remove an agent")
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
