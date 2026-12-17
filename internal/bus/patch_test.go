package bus

import "testing"

// Patch is how an edit reaches a message that is already queued. The slot gets a
// corrected COPY rather than an in-place change, because Fanout stores one *Event
// in several agents' queues at once: the gateway rewriting it would rewrite what
// some poll is reading this instant, and -race would rightly call that out.
func TestQueuePatchReplacesACopy(t *testing.T) {
	q := NewQueue(4)
	a := &Event{Kind: "message", ChannelID: "c1", MessageID: "m1", Text: "第一段"}
	b := &Event{Kind: "message", ChannelID: "c2", MessageID: "m2", Text: "別頻道的"}
	q.Push(a)
	q.Push(b)

	if n := q.Patch("c1", "m1", func(e *Event) { e.Text = "第一段（改過）" }); n != 1 {
		t.Fatalf("patch reported %d, want 1", n)
	}
	if a.Text != "第一段" {
		t.Fatalf("Patch wrote through to the caller's event: %q", a.Text)
	}
	got, _ := q.Drain(nil)
	if !eq(texts(got), []string{"第一段（改過）", "別頻道的"}) {
		t.Fatalf("drain = %v, want the patched text in the patched slot", texts(got))
	}
}

// A patch that names the wrong channel or the wrong message must not touch
// anything: message ids are unique per channel, not globally.
func TestQueuePatchOnlyTheNamedMessage(t *testing.T) {
	q := NewQueue(4)
	q.Push(&Event{Kind: "message", ChannelID: "c1", MessageID: "m1", Text: "a"})
	q.Push(&Event{Kind: "message", ChannelID: "c2", MessageID: "m2", Text: "b"})

	poke := func(ch, id string) int {
		return q.Patch(ch, id, func(e *Event) { e.Text = "x" })
	}
	if n := poke("c9", "m1"); n != 0 {
		t.Fatalf("wrong channel patched %d", n)
	}
	if n := poke("c1", "m9"); n != 0 {
		t.Fatalf("wrong message id patched %d", n)
	}
	got, _ := q.Drain(nil)
	if !eq(texts(got), []string{"a", "b"}) {
		t.Fatalf("a miss changed the queue: %v", texts(got))
	}

	// What a poll has already taken is off the ring, so it is out of reach: an
	// answer on its way out keeps the words it was given.
	if n := poke("c1", "m1"); n != 0 {
		t.Fatalf("a drained event must not be patchable, got %d", n)
	}
}

// Every slot, including the ones the ring pointer has wrapped around to: Patch's
// index arithmetic has to agree with Drain's.
func TestQueuePatchFindsEverySlot(t *testing.T) {
	q := NewQueue(4)
	for _, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		q.Push(&Event{Kind: "message", ChannelID: "c", MessageID: id, Text: id})
	}
	if q.Stats().Size != 4 {
		t.Fatalf("size = %d, want 4 (the oldest was dropped)", q.Stats().Size)
	}
	for _, id := range []string{"m2", "m3", "m4", "m5"} {
		if n := q.Patch("c", id, func(e *Event) { e.Text = id + "!" }); n != 1 {
			t.Fatalf("patch of %s hit %d, want 1", id, n)
		}
	}
	got, _ := q.Drain(nil)
	if !eq(texts(got), []string{"m2!", "m3!", "m4!", "m5!"}) {
		t.Fatalf("after patching every slot: %v", texts(got))
	}
}

// Fanout put the SAME event in both queues, so a patch has to reach both of them
// and still leave each queue holding its own copy -- one of those agents may have
// polled already and be reading it.
func TestHubPatchMessageReachesEveryQueue(t *testing.T) {
	h := NewHub(4, []string{"a", "b"}, nil)
	qa, ok := h.Queue("a")
	if !ok {
		t.Fatal("agent a has no queue")
	}
	qb, ok := h.Queue("b")
	if !ok {
		t.Fatal("agent b has no queue")
	}
	shared := &Event{Kind: "message", ChannelID: "c1", MessageID: "m1", Text: "同一個事件"}
	qa.Push(shared)
	qb.Push(shared)

	if n := h.PatchMessage("c1", "m1", func(e *Event) { e.Text = "同一個事件（改過）" }); n != 2 {
		t.Fatalf("patched %d queues, want 2", n)
	}
	if shared.Text != "同一個事件" {
		t.Fatalf("Patch reached through to the shared event: %q", shared.Text)
	}
	ga, _ := qa.Drain(nil)
	gb, _ := qb.Drain(nil)
	if ga[0].Text != "同一個事件（改過）" || gb[0].Text != "同一個事件（改過）" {
		t.Fatalf("patch did not reach every queue: %q / %q", ga[0].Text, gb[0].Text)
	}
	if ga[0] == gb[0] {
		t.Fatal("each queue must hold its own copy after a patch")
	}
	if n := h.PatchMessage("c1", "m1", func(e *Event) {}); n != 0 {
		t.Fatalf("an empty hub must patch nothing, got %d", n)
	}
}
