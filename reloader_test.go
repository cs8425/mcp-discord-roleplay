// reloader_test.go drives the routing-file watcher without a timer: check() is the
// whole behaviour, and what matters is who gets swapped in, who keeps the old table,
// and what is said out loud when a reload can only be half done.

package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mcp-discord-roleplay/internal/config"
	"mcp-discord-roleplay/internal/router"
	"mcp-discord-roleplay/internal/tools"
)

func watchRouting(t *testing.T, body string) (*config.Config, string, *bytes.Buffer) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routing.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load([]string{"-selftest", "-dry-run", "-config=" + path})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	buf := &bytes.Buffer{}
	return cfg, path, buf
}

func TestReloaderSwapsTableAndSettings(t *testing.T) {
	const before = `{"agents":[{"id":"default","targets":["room"]}],"targets":[{"alias":"room","id":"channel:6000000000000000001","read":true,"write":true}],"settings":{"poll_settle_ms":500}}`
	const after = `{"agents":[{"id":"default","targets":["room","other"]}],"targets":[{"alias":"room","id":"channel:6000000000000000001","read":true,"write":true},{"alias":"other","id":"channel:6000000000000000002","read":true}],"settings":{"poll_settle_ms":250}}`

	cfg, path, buf := watchRouting(t, before)
	rt, err := router.New(cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	deps := &tools.Deps{Cfg: cfg, Router: rt, StartedAt: time.Now()}
	deps.SetTuning(cfg.Tuning(cfg.Routing.Settings))
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := newReloader(cfg, rt, deps, nil, log)

	// The watcher starts with the file already stamped and digested, so an unchanged
	// file costs one stat and no words.
	r.seed()
	r.check()
	if strings.Contains(buf.String(), "reloaded") {
		t.Fatalf("an unchanged file was reloaded: %q", buf.String())
	}
	if got := deps.Tune().PollSettleMS; got != 500 {
		t.Fatalf("startup settings not applied: settle_ms = %d, want 500", got)
	}

	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	r.check()
	if !strings.Contains(buf.String(), "routing reloaded") {
		t.Fatalf("a real change went unnoticed: %q", buf.String())
	}
	if got := deps.Tune().PollSettleMS; got != 250 {
		t.Fatalf("settle_ms after reload = %d, want 250", got)
	}
	// The agent list did not change, so no restart warning.
	if strings.Contains(buf.String(), "restart") {
		t.Fatalf("a same-agent reload warned about restarting: %q", buf.String())
	}

	// A file that no longer parses must leave everything exactly where it was: a
	// half-saved edit should not take the agent's channels away.
	buf.Reset()
	if err := os.WriteFile(path, []byte(`{"targets": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.check()
	if !strings.Contains(buf.String(), "keeping the previous table") {
		t.Fatalf("a broken file did not say what it did instead: %q", buf.String())
	}
	if got := deps.Tune().PollSettleMS; got != 250 {
		t.Fatalf("a broken file changed the running numbers: %d", got)
	}
	// The same broken file must not shout every tick: its digest is remembered even
	// though the parse failed.
	buf.Reset()
	r.check()
	if buf.Len() != 0 {
		t.Fatalf("the same broken file complained again: %q", buf.String())
	}

	// A new agent is the reload that cannot finish itself: its queue is built at
	// startup, so the watcher has to say so rather than let a persona go quiet.
	if err := os.WriteFile(path, []byte(`{"agents":[{"id":"default","targets":["room"]},{"id":"newone","targets":["room"]}],"targets":[{"alias":"room","id":"channel:6000000000000000001","read":true,"write":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.check()
	if !strings.Contains(buf.String(), "restart to add or remove an agent") {
		t.Fatalf("an added agent did not produce the restart warning: %q", buf.String())
	}
}

// With no file to watch the watcher simply does not run, so --routing-reload=0 means
// "read it once at startup" rather than "complain about a missing path".
func TestReloaderOffDoesNotRun(t *testing.T) {
	cfg, _, buf := watchRouting(t, `{"targets":[{"alias":"room","id":"channel:6000000000000000001"}]}`)
	cfg.RoutingReload = 0
	rt, err := router.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	deps := &tools.Deps{Cfg: cfg, Router: rt, StartedAt: time.Now()}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	done := make(chan struct{})
	go func() {
		newReloader(cfg, rt, deps, nil, log).run(t.Context(), done)
		close(done)
	}()
	<-time.After(20 * time.Millisecond)
	if strings.Contains(buf.String(), "routing") {
		t.Fatalf("the disabled watcher had things to say: %q", buf.String())
	}
}

// The two stages, told apart. A rewrite of the SAME text moves the stamp, so stage
// one fires and it is stage two -- the digest -- that stops a reload; and the new
// stamp is remembered, so the tick after that does not even read the file. A real
// edit still has to get through, with the settings block that rides along with it.
func TestReloaderIdenticalRewriteIsQuiet(t *testing.T) {
	cfg, path, buf := watchRouting(t, `{"agents":[{"id":"default","targets":["room"]}],"targets":[{"alias":"room","id":"channel:7000000000000000001","read":true,"write":true}]}`)
	rt, err := router.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	deps := &tools.Deps{Cfg: cfg, Router: rt, StartedAt: time.Now()}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := newReloader(cfg, rt, deps, nil, log)
	r.seed()

	later := time.Now().Add(2 * time.Second) // "different" is not "after": an older stamp counts too
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	r.check()
	if buf.Len() != 0 {
		t.Fatalf("an identical rewrite was treated as a change: %q", buf.String())
	}
	if !r.mtime.Equal(later) || r.size <= 0 {
		t.Fatalf("the new stamp was not remembered (mtime=%s size=%d): the gate would re-read every tick", r.mtime, r.size)
	}

	body := `{"agents":[{"id":"default","targets":["room"]}],"targets":[{"alias":"room","id":"channel:7000000000000000001","read":true,"write":true}],"settings":{"poll_settle_ms":375}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r.check()
	if !strings.Contains(buf.String(), "routing reloaded") {
		t.Fatalf("a real edit after an identical rewrite went unnoticed: %q", buf.String())
	}
	if got := deps.Tune().PollSettleMS; got != 375 {
		t.Fatalf("settle_ms after that reload = %d, want 375", got)
	}
}
