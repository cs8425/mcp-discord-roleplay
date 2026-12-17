// Package tools holds the MCP tool definitions and handlers. Every handler
// gets the caller's router.Principal from ctx and answers with compact JSON in
// a single text content part (plus inline image parts when media=inline).
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcp "mcptransport"

	"mcp-discord-roleplay/internal/bus"
	"mcp-discord-roleplay/internal/config"
	"mcp-discord-roleplay/internal/discord"
	"mcp-discord-roleplay/internal/files"
	"mcp-discord-roleplay/internal/media"
	"mcp-discord-roleplay/internal/router"
)

// Deps is what a tool handler needs. It is built once in main and shared;
// every field is safe for concurrent use.
type Deps struct {
	Cfg        *config.Config
	Router     *router.Router
	Hub        *bus.Hub // one queue per agent; the inbound fan-out target
	DC         *discord.Client
	Files      *files.Store   // sandbox for send's file paths; nil-safe, reports files_disabled
	Media      *media.Fetcher // inbound attachments for poll; nil means poll reports metadata only
	MediaSweep *media.Report  // what the startup cache sweep did; nil when it did not run
	Stopping   chan struct{}  // closed as soon as shutdown begins
	StartedAt  time.Time
	Log        *slog.Logger // operator-facing bookkeeping; nil falls back to a sink

	// rt and tune hold the hot-reloaded answers, swapping Router and the part of Cfg
	// that routing.json's settings block may override. They are atomic because the
	// watcher rewrites them while polls are reading: a call sees either the table it
	// started with or the new one, never half of each. Both stay nil until a reload
	// happens, which means "answer from the fields this Deps was built with" — so a
	// test's Deps, or a main started with --routing-reload=0, needs no changes.
	rt   atomic.Pointer[router.Router]
	tune atomic.Pointer[config.Tuning]

	toolNames []string // filled in by RegisterAll, reported by discord_status

	// last maps an agent id to the target it most recently spoke to, which is
	// what discord_send to:"last" resolves against. Per-agent on purpose: two
	// personas sharing one server must not inherit each other's conversation.
	// Deps is only ever used through a pointer, so this lock is never copied.
	last sync.Map

	// pollAt records when each agent last drained its queue, so discord_status
	// can show which persona stopped polling (and is therefore dropping events
	// at the queue cap).
	pollMu sync.Mutex
	pollAt map[string]time.Time

	// up answers "is the gateway listening?" for the poll reason. nil means ask
	// DC, which is what production does; a test injects its own answer, because a
	// client that was never started is indistinguishable from one that died.
	up func() bool

	// snapshot is the same escape hatch for discord_status, which needs more than
	// a yes/no: its gateway state reads started, connected and ready separately.
	// nil means ask DC, which is what production does.
	snapshot func() discord.Snapshot
}

// route is the routing table in force for this call: the reloaded one when the
// watcher has installed one, the startup one otherwise.
func (d *Deps) route() *router.Router {
	if p := d.rt.Load(); p != nil {
		return p
	}
	return d.Router
}

// hasRouter is the "can this build answer routing questions at all" check that
// several handlers make before they resolve a target.
func (d *Deps) hasRouter() bool { return d.route() != nil }

// Tune is the budget and timing numbers in force for this call: the startup
// configuration with routing.json's settings block applied on top, when the file
// has one. Numbers read that way go through here rather than d.Cfg, so a reload
// cannot change a budget underneath a poll that is mid-drain.
func (d *Deps) Tune() config.Tuning {
	if p := d.tune.Load(); p != nil {
		return *p
	}
	if d.Cfg == nil {
		return config.Tuning{}
	}
	// Nothing installed a snapshot (a hand-built Deps in a test): read the file's
	// settings straight off the config, so the same rules apply either way.
	var s *config.Settings
	if d.Cfg.Routing != nil {
		s = d.Cfg.Routing.Settings
	}
	return d.Cfg.Tuning(s)
}

// SetRouter installs a freshly parsed routing table. The old one is not touched,
// so a call already answering finishes on the rules it resolved against.
func (d *Deps) SetRouter(rt *router.Router) { d.rt.Store(rt) }

// SetTuning installs the effective settings of the current routing file.
func (d *Deps) SetTuning(t config.Tuning) { d.tune.Store(&t) }

// gatewayUp is the only place that reads the connection state for an answer:
// a poll that found nothing on a deaf socket says "disconnected" rather than
// the "timeout" a quiet channel deserves.
func (d *Deps) gatewayUp() bool {
	if d.up != nil {
		return d.up()
	}
	return d.DC != nil && d.DC.Connected()
}

// gatewaySnapshot is discord_status' one access path to the gateway state: the
// wire and the panel must never disagree about what they saw. A Deps without a
// client (selftest, unit tests) gets the zero value, which the state machine
// reads as "down" rather than panicking over a nil pointer.
func (d *Deps) gatewaySnapshot() discord.Snapshot {
	if d.snapshot != nil {
		return d.snapshot()
	}
	if d.DC == nil {
		return discord.Snapshot{}
	}
	return d.DC.Snapshot()
}

// ToolName is how a tool is actually called: the bare kind plus --tool-prefix,
// exactly as the registry registered it. Every sentence this server shows the
// model runs through here, because a model follows those words -- prose that
// hard-codes "discord_status" sends it looking for a tool it may not have.
func ToolName(prefix, kind string) string { return prefix + kind }

// prefix is --tool-prefix as the registry sees it; empty means bare names.
func (d *Deps) prefix() string {
	if d == nil || d.Cfg == nil {
		return ""
	}
	return d.Cfg.ToolPrefix
}

// toolStatus, toolPoll and toolSend name the three tools for prose. Three named
// helpers rather than d.tool("status") so a typo cannot compile into advice that
// points at a tool nobody registered.
func (d *Deps) toolStatus() string { return ToolName(d.prefix(), "status") }
func (d *Deps) toolPoll() string   { return ToolName(d.prefix(), "poll") }
func (d *Deps) toolSend() string   { return ToolName(d.prefix(), "send") }

// toolHistory, toolGet and toolChannels do the same for the three read tools.
// They are named here rather than spelled inline because "history" in prose has
// to survive --tool-prefix: advice that points at a tool nobody registered is
// worse than no advice.
func (d *Deps) toolHistory() string  { return ToolName(d.prefix(), "history") }
func (d *Deps) toolGet() string      { return ToolName(d.prefix(), "get") }
func (d *Deps) toolChannels() string { return ToolName(d.prefix(), "channels") }

// RegisterAll registers the tools available in this build. Each is declared with
// its bare name and picks up --tool-prefix from the registry; the constructors
// are handed the same prefix so the text they write names the tools the way the
// caller has to type them.
//
// A fact about THIS process that a model cannot read off its own answers (the
// Message Content intent is off; sends are dry-run) is appended to the one tool
// that has to live with it. It belongs to the description, not to every answer:
// the description travels once per session, while a warning in the payload would
// be paid for again on every single call.
func RegisterAll(reg *mcp.Registry, d *Deps) error {
	d.toolNames = nil
	plan := []struct {
		tool *mcp.Tool
		fn   mcp.Handler
	}{
		{statusTool(d.prefix()), d.handleStatus},
		{sendTool(d.prefix()), d.handleSend},
		{pollTool(d.prefix()), d.handlePoll},
		{historyTool(d.prefix()), d.handleHistory},
		{getTool(d.prefix()), d.handleGet},
		{channelsTool(d.prefix()), d.handleChannels},
	}
	for _, p := range plan {
		// Names are still bare at this point -- the registry prefixes them as it
		// registers -- which is what deploymentNote keys on.
		if extra := d.deploymentNote(p.tool.Name); extra != "" {
			p.tool.Description += " " + extra
		}
		if err := reg.Register(p.tool, p.fn); err != nil {
			return fmt.Errorf("register %s: %w", p.tool.Name, err)
		}
		d.toolNames = append(d.toolNames, p.tool.Name)
	}
	sort.Strings(d.toolNames)
	return nil
}

// deploymentNote states, for one tool, the single thing about this process that
// changes how its answers must be read. "" means nothing to add, which is the
// common case: a build with the intent on and delivery real needs no caveat.
func (d *Deps) deploymentNote(name string) string {
	if d == nil || d.Cfg == nil {
		return ""
	}
	switch name {
	case "poll":
		if !d.Cfg.MessageContentEnabled() {
			return "In this deployment the Message Content intent is off, so incoming " +
				"text is usually empty: a poll proves that something arrived, not what " +
				"was said. Three cases still arrive with text: messages that @-mention " +
				"this bot, DMs with it, and its own sends. Stickers are unaffected -- " +
				"their placeholder and picture are built from sticker_items, not from " +
				"content."
		}
	case "send":
		if d.Cfg.DryRun {
			return "This process runs with --dry-run: sends are logged, not delivered to Discord."
		}
	}
	return ""
}

// principal returns the caller identity, defaulting to the process agent so a
// handler is never surprised by a missing value.
func (d *Deps) principal(ctx context.Context) router.Principal {
	p := router.FromContext(ctx)
	if p.AgentID == "" {
		p.AgentID = d.Cfg.AgentID
	}
	return p
}

// debug returns the logger a handler writes its bookkeeping line to. Wire
// answers carry only what the model needs in order to act; the rest (snowflakes,
// timings, byte counts, which channel a DM resolved to) lands here, and the
// operator raises --log-level=debug to see it. Tests build a Deps without a
// logger, so nil degrades to a sink instead of a panic.
func (d *Deps) debug() *slog.Logger {
	if d.Log == nil {
		return devNull
	}
	return d.Log
}

var devNull = slog.New(slog.NewTextHandler(io.Discard, nil))

// ---------------------------------------------------------------------------
// result helpers
// ---------------------------------------------------------------------------

// jsonResult marshals v compactly into a single text part. Map keys are sorted
// by encoding/json, so output is deterministic.
//
// HTML escaping is off, and that is the whole reason this is a function and not
// a json.Marshal call: Go's default turns `<`, `>` and `&` into six-byte \u003c
// sequences, and these payloads are full of them -- every `<:name:img@1>` handle,
// every `<@id>` mention, every CDN url with `&` in its query. That escape survives
// one layer of parsing, so whoever reads a raw log line sees \u003c where the
// message said `<`, and the wire pays about ten bytes per handle -- against
// --poll-max-bytes that is money. Nothing here needs HTML-safety: this text goes to
// a JSON parser, not into a page.
func jsonResult(v any) *mcp.ToolResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return mcp.ResultError("internal: cannot encode result: " + err.Error())
	}
	// Encode appends a newline; the answer used to come from Marshal, which does
	// not, and callers diff these strings in tests.
	return mcp.ResultText(strings.TrimSuffix(buf.String(), "\n"))
}

// errResult builds an isError result carrying a machine-readable code plus a
// hint the model can act on. There is no "ok": the tool result's own isError
// already says whether the call worked, and neither pollWire nor sendWire
// repeats it -- one fact does not need two bits.
func errResult(code, hint string, extra map[string]any) *mcp.ToolResult {
	m := map[string]any{"error": code}
	if hint != "" {
		m["hint"] = hint
	}
	for k, v := range extra {
		m[k] = v
	}
	res := jsonResult(m)
	res.IsError = true
	return res
}

// decodeArguments unmarshals a tools/call argument blob. An empty blob is
// accepted as an empty object so zero-argument calls work.
func decodeArguments(call *mcp.Call, target any) error {
	if len(call.Arguments) == 0 {
		return nil
	}
	if err := json.Unmarshal(call.Arguments, target); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}
