// poll_settle_test.go covers what a poll does with time and with other bots: hold
// a found batch for one short window so the follow-up sentence joins the answer,
// and let non-human speech through only where the routing table (or this agent's
// own override) asked for it.

package tools

import (
	"context"
	"testing"
	"time"

	"mcp-discord-roleplay/internal/bus"
	"mcp-discord-roleplay/internal/router"
)

// settleRouting spells out four channels, each with a different answer to "whose
// words may this agent see here". The polls below run as the fixture's own agent,
// "default". "nobody" exists to prove an agent-level override beats the target.
const settleRouting = `{
  "agents": [
    {"id": "default", "targets": ["quiet", "bots", "hooks", "mixed"]},
    {"id": "nobody", "targets": [{"alias": "bots", "bots": false}]}
  ],
  "targets": [
    {"alias": "quiet", "id": "channel:4000000000000000001", "read": true, "write": true},
    {"alias": "bots", "id": "channel:4000000000000000002", "read": true, "write": true, "bots": true},
    {"alias": "hooks", "id": "channel:4000000000000000003", "read": true, "write": true, "webhooks": true},
    {"alias": "mixed", "id": "channel:4000000000000000004", "read": true, "write": true, "bots": true}
  ],
  "unknown_channel": "ignore"
}`

const (
	quietChan = "4000000000000000001"
	botsChan  = "4000000000000000002"
	hooksChan = "4000000000000000003"
)

// chMsg is evMsg with the two non-human bits the routing table consults.
func chMsg(id, chanID, text string, bot, webhook bool) *bus.Event {
	return &bus.Event{
		Kind:        bus.KindMessage,
		Ts:          time.Now(),
		Time:        "2026-01-01T00:00:00Z",
		Target:      "channel:" + chanID,
		ChannelID:   chanID,
		ChannelName: "settle",
		MessageID:   id,
		Author:      bus.Author{ID: "u1", Name: "speaker", Tag: "speaker#0001", Bot: bot, Webhook: webhook},
		Text:        text,
	}
}

// The routing table's own answer, three ways: a channel that did not ask for bots
// loses them, one that did keeps them, and a webhook (whose author Discord also
// marks as a bot) needs its own gate.
func TestPollBotsFollowTheRoutingTable(t *testing.T) {
	d := newDeps(t, pollRoutingCfg(t, settleRouting))
	connected(d)

	push(t, d, "default",
		chMsg("q1", quietChan, "機器人在這", true, false),
		chMsg("q2", quietChan, "人在這", false, false))
	out := pollOK(t, d, `{"max_wait":1}`)
	if got := wireText(t, out, 0); got != "人在這" {
		t.Fatalf("quiet channel = %q, want only the human's words", got)
	}
	if len(msgs(t, out)) != 1 {
		t.Fatalf("quiet channel kept %d messages, want 1", len(msgs(t, out)))
	}

	push(t, d, "default",
		chMsg("b1", botsChan, "機器人在這", true, false),
		chMsg("h1", hooksChan, "webhook 在這", true, true))
	// One conversation per answer (2026-11-22), so the two channels come back in two
	// polls -- oldest first. What matters here is that NEITHER was thrown away for
	// being spoken by a non-human.
	out = pollOK(t, d, `{"max_wait":1}`)
	if len(msgs(t, out)) != 1 || wireText(t, out, 0) != "機器人在這" {
		t.Fatalf("bots channel = %v, want its bot's message", out["messages"])
	}
	out = pollOK(t, d, `{"max_wait":1}`)
	if len(msgs(t, out)) != 1 || wireText(t, out, 0) != "webhook 在這" {
		t.Fatalf("webhooks channel = %v, want the webhook's message", out["messages"])
	}

	// A webhook on a channel that opened `bots` but not `webhooks` is still foreign:
	// the two gates are separate questions, and a channel that wants the bot's own
	// chatter does not necessarily want every integration posting through it.
	push(t, d, "default", chMsg("h2", botsChan, "錯地方的 webhook", true, true))
	// An answer with nothing in it carries no `messages` array at all, so the proof is
	// the words it does give: nothing deliverable, and why. q1 (the quiet channel's
	// bot) is still queued behind h2, hence the two.
	out = pollOK(t, d, `{"max_wait":1}`)
	wantStr(t, out, "reason", "timeout")
	wantStr(t, out, "waiting", "2 bot")
}

// ignore_bots stays the caller's veto: false opens a human-only channel, true closes
// one the routing table opened.
func TestPollIgnoreBotsOverridesRouting(t *testing.T) {
	d := newDeps(t, pollRoutingCfg(t, settleRouting))
	connected(d)

	push(t, d, "default", chMsg("b2", botsChan, "bots 頻道的機器人", true, false))
	// An empty answer carries no `messages` key at all, so what proves the veto worked
	// is the reason it gives for holding everything back.
	if out := pollOK(t, d, `{"max_wait":1,"ignore_bots":true}`); out["waiting"] != "1 bot" {
		t.Fatalf("ignore_bots:true did not close the channel: %v", out)
	}

	// The veto does not consume anything: b2 is still queued, and a caller may now
	// ask for what the table refused. It also opens a channel the table never opened
	// (quiet), which is the point of making the parameter tri-state rather than a
	// switch on top of a global default. b2 is older, so it answers first.
	push(t, d, "default", chMsg("q3", quietChan, "quiet 頻道的機器人", true, false))
	if out := pollOK(t, d, `{"max_wait":1,"ignore_bots":false}`); len(msgs(t, out)) != 1 || wireText(t, out, 0) != "bots 頻道的機器人" {
		t.Fatalf("ignore_bots:false = %v, want the older bot's words", out["messages"])
	}
	if out := pollOK(t, d, `{"max_wait":1,"ignore_bots":false}`); len(msgs(t, out)) != 1 || wireText(t, out, 0) != "quiet 頻道的機器人" {
		t.Fatalf("ignore_bots:false on a human-only channel = %v, want its bot's words", out["messages"])
	}
}

// An agent may tighten what its target allows: "nobody" reads the same bots channel
// as "default" but says no.
func TestPollAgentBotsOverrideBeatsTarget(t *testing.T) {
	d := newDeps(t, pollRoutingCfg(t, settleRouting))
	connected(d)

	push(t, d, "nobody", chMsg("b3", botsChan, "機器人在這", true, false))
	ctx := router.WithPrincipal(context.Background(), router.Principal{AgentID: "nobody"})
	out, err := pollTry(d, ctx, `{"max_wait":1}`)
	if err != nil {
		t.Fatalf("poll as nobody: %v", err)
	}
	if out["waiting"] != "1 bot" {
		t.Fatalf("the agent-level bots:false was ignored: %v", out)
	}
	// The same channel, the same message, the agent that did not refuse it.
	push(t, d, "default", chMsg("b4", botsChan, "機器人在這", true, false))
	if out := pollOK(t, d, `{"max_wait":1}`); len(msgs(t, out)) != 1 {
		t.Fatalf("default lost its bots:true: %v", out["messages"])
	}
}

// The window itself: an answer that already has a message waits one settle window,
// and what lands inside it joins the SAME answer instead of the next one.
func TestPollSettleGathersTheFollowUp(t *testing.T) {
	d := newDeps(t, pollRoutingCfg(t, settleRouting, "-poll-settle-ms=250"))
	connected(d)

	push(t, d, "default", chMsg("s1", quietChan, "我今天去買菜", false, false))
	done := make(chan map[string]any, 1)
	perr := make(chan error, 1)
	go func() {
		out, err := pollTry(d, context.Background(), `{"max_wait":3}`)
		perr <- err
		done <- out
	}()
	time.Sleep(80 * time.Millisecond) // inside the window, not before it started
	push(t, d, "default", chMsg("s2", quietChan, "結果忘記帶錢包", false, false))

	if err := <-perr; err != nil {
		t.Fatalf("poll: %v", err)
	}
	out := <-done
	list := msgs(t, out)
	if len(list) != 2 {
		t.Fatalf("settle window kept %d messages, want both sentences of the thought: %v", len(list), list)
	}
	if got := wireText(t, out, 0); got != "我今天去買菜" {
		t.Errorf("first = %q", got)
	}
	if got := wireText(t, out, 1); got != "結果忘記帶錢包" {
		t.Errorf("second = %q", got)
	}
	if left := queueLen(t, d, "default"); left != 0 {
		t.Errorf("queue left %d, want 0 -- the requeued batch must not be duplicated", left)
	}
}

// The window is one per call and is skipped when the answer already stopped on its
// own limit: a batch that hit `limit` is a batch whose caller can poll again right
// away, so waiting would only add latency to a busy channel.
func TestPollSettleSkippedByOwnLimit(t *testing.T) {
	d := newDeps(t, pollRoutingCfg(t, settleRouting, "-poll-settle-ms=500"))
	connected(d)

	push(t, d, "default",
		chMsg("l1", quietChan, "一", false, false),
		chMsg("l2", quietChan, "二", false, false),
		chMsg("l3", quietChan, "三", false, false))

	start := time.Now()
	out := pollOK(t, d, `{"max_wait":3,"limit":2}`)
	took := time.Since(start)
	if len(msgs(t, out)) != 2 {
		t.Fatalf("limit ignored: %v", out["messages"])
	}
	if took >= 500*time.Millisecond {
		t.Fatalf("waited %v for a batch that stopped on its own limit", took)
	}
	// The third is still there for the next call.
	out = pollOK(t, d, `{"max_wait":1}`)
	if got := wireText(t, out, 0); got != "三" {
		t.Errorf("next poll = %q, want the message the limit held back", got)
	}
}

// What the window is really for at the other end: an edit that lands while we are
// waiting corrects the message we are about to quote, because the batch is back in
// the queue during the wait rather than in our hands.
func TestPollSettleCatchesAnEditInTheWindow(t *testing.T) {
	d := newDeps(t, pollRoutingCfg(t, settleRouting, "-poll-settle-ms=250"))
	connected(d)

	push(t, d, "default", chMsg("e1", quietChan, "明天見！", false, false))
	done := make(chan map[string]any, 1)
	perr := make(chan error, 1)
	go func() {
		out, err := pollTry(d, context.Background(), `{"max_wait":3}`)
		perr <- err
		done <- out
	}()
	time.Sleep(80 * time.Millisecond)
	if n := d.Hub.PatchMessage(quietChan, "e1", func(e *bus.Event) { e.Text = "明天下午兩點見！" }); n != 1 {
		t.Fatalf("patched %d queues during the window, want 1", n)
	}

	if err := <-perr; err != nil {
		t.Fatalf("poll: %v", err)
	}
	out := <-done
	if got := wireText(t, out, 0); got != "明天下午兩點見！" {
		t.Fatalf("the answer quoted %q, want the corrected text", got)
	}
}
