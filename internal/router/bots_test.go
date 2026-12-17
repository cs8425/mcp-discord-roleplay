// bots_test.go covers the two gates that decide whether non-human speech is worth
// this agent's context: `bots` for a bot app talking, `webhooks` for an integration
// posting. They default off, because the ordinary reason a channel is in the routing
// file is that people talk in it.

package router

import "testing"

func TestBotsWebhooksGates(t *testing.T) {
	rt := newRouter(t, `{
	  "agents": [
	    {"id": "wide", "targets": ["room", {"alias": "feed", "bots": true, "webhooks": true}]},
	    {"id": "strict", "targets": [{"alias": "room", "bots": false, "webhooks": false}]},
	    {"id": "hooky", "targets": [{"alias": "room", "bots": false}]}
	  ],
	  "targets": [
	    {"alias": "room", "id": "channel:5000000000000000001", "bots": true, "webhooks": true},
	    {"alias": "feed", "id": "channel:5000000000000000002"}
	  ]
	}`)

	room := rt.RuleForChannel("5000000000000000001")
	if room == nil {
		t.Fatal("room did not resolve by channel id")
	}
	if !room.Bots || !room.Webhooks {
		t.Fatalf("room lost its target-level gates: %+v", room)
	}

	feed := rt.RuleForChannel("5000000000000000002")
	if feed == nil {
		t.Fatal("feed did not resolve by channel id")
	}
	if feed.Bots || feed.Webhooks {
		t.Fatalf("bots/webhooks must default off, got %+v", feed)
	}

	// An agent may open a channel the target left quiet...
	if g := rt.GrantFor(Principal{AgentID: "wide"}, feed); !g.Bots || !g.Webhooks {
		t.Fatalf("the agent-level widening was ignored: %+v", g)
	}
	// ...and close one the target opened.
	if g := rt.GrantFor(Principal{AgentID: "strict"}, room); g.Bots || g.Webhooks {
		t.Fatalf("the agent-level tightening was ignored: %+v", g)
	}
	// The two bits do not leak into each other: a caller who only wants the webhook
	// feed, not the bot apps, says so with one key.
	if g := rt.GrantFor(Principal{AgentID: "hooky"}, room); g.Bots || !g.Webhooks {
		t.Fatalf("bots and webhooks are not independent: %+v", g)
	}
	// An agent the file says nothing about falls back to the target's own answer.
	if g := rt.GrantFor(Principal{AgentID: "nobody"}, room); !g.Bots || !g.Webhooks {
		t.Fatalf("a stranger agent lost the target defaults: %+v", g)
	}
}

// A rule nobody owns still answers with the target's defaults rather than panicking
// or reporting "everything", because the poll asks this question for every event it
// has never seen before.
func TestGrantForWithoutRules(t *testing.T) {
	rt := newRouter(t, `{
	  "targets": [{"alias": "room", "id": "channel:5000000000000000001", "bots": true}]
	}`)
	if g := rt.GrantFor(Principal{AgentID: "a"}, nil); g.Bots || g.Webhooks || g.Read {
		t.Fatalf("a nil rule must grant nothing, got %+v", g)
	}
	room := rt.RuleForChannel("5000000000000000001")
	if room == nil {
		t.Fatal("room did not resolve")
	}
	if g := rt.GrantFor(Principal{AgentID: "a"}, room); !g.Bots || g.Webhooks {
		t.Fatalf("target default not carried: %+v", g)
	}
}
