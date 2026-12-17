// update_test.go covers MESSAGE_UPDATE: what the normalizer claims about a webhook
// post, and what an edit does to a message that is already sitting in an agent's
// queue waiting to be polled.

package discord

import (
	"log/slog"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"mcp-discord-roleplay/internal/bus"
)

// editStamp is discordgo's shape for "this message was edited": the field is a
// *time.Time, because a partial MESSAGE_UPDATE payload says "not sent" with a nil.
func editStamp() *time.Time {
	t := time.Now()
	return &t
}

func updateClient(t *testing.T) (*Client, *bus.Queue) {
	t.Helper()
	c, _ := logClient(slog.LevelDebug)
	c.cfg = testCfg(t)
	c.hub = bus.NewHub(8, []string{"default"}, nil)
	q, ok := c.hub.Queue("default")
	if !ok {
		t.Fatal("the fixture hub has no queue for the default agent")
	}
	return c, q
}

// A webhook post carries webhook_id. Discord usually also sets author.bot for it,
// but the payload does not promise that, so the gate cannot rely on the author's own
// flag alone -- and the reason the two are worth splitting is that a channel may
// want one kind of non-human speech and not the other.
func TestNormalizeWebhookAuthorIsNonHuman(t *testing.T) {
	c, _ := logClient(slog.LevelInfo)
	c.cfg = testCfg(t)

	msg := &discordgo.Message{
		ID: "1", ChannelID: "2", Content: "部署完成",
		Author:    &discordgo.User{ID: "w1", Username: "ci"}, // author carries no bot flag
		WebhookID: "w9",
	}
	ev := c.normalize(nil, msg)
	if !ev.Author.Webhook {
		t.Error("webhook_id present but Author.Webhook is false")
	}
	if !ev.Author.Bot {
		t.Error("a webhook post must not look human to the bot gate")
	}

	// A member's message is neither.
	plain := &discordgo.Message{
		ID: "2", ChannelID: "2", Content: "早",
		Author: &discordgo.User{ID: "u1", Username: "ami"},
	}
	if ev := c.normalize(nil, plain); ev.Author.Webhook || ev.Author.Bot {
		t.Errorf("a member's message came out non-human: %+v", ev.Author)
	}
}

// The edit path: a corrected sentence replaces the one a poll has not taken yet, so
// the model is not quoted the version with the typo in it.
func TestOnMessageUpdatePatchesTheQueuedEvent(t *testing.T) {
	c, q := updateClient(t)
	q.Push(&bus.Event{
		Kind: bus.KindMessage, ChannelID: "2", MessageID: "1",
		Text:   "明天見！",
		Author: bus.Author{ID: "u1", Name: "ami"},
	})

	c.onMessageUpdate(nil, &discordgo.MessageUpdate{Message: &discordgo.Message{
		ID:              "1",
		ChannelID:       "2",
		Content:         "明天下午兩點見！",
		EditedTimestamp: editStamp(),
		Author:          &discordgo.User{ID: "u1", Username: "ami"},
	}})

	got, _ := q.Drain(nil)
	if len(got) != 1 {
		t.Fatalf("queue holds %d events, want 1", len(got))
	}
	if got[0].Text != "明天下午兩點見！" {
		t.Fatalf("queued text = %q, want the corrected sentence", got[0].Text)
	}
}

// A MESSAGE_UPDATE is also how Discord announces a pin, a flag or a thread, and it
// arrives with only the changed fields filled in. So: an update without
// edited_timestamp is not an edit and must touch nothing; a partial payload must not
// erase what it left out; and only the message it names may be touched.
func TestOnMessageUpdateIgnoresNonEditsAndPartialPayload(t *testing.T) {
	c, q := updateClient(t)
	hum := &discordgo.User{ID: "u1", Username: "ami"}

	// try puts one known event in the queue, runs one update through the handler, and
	// reports what the queued event says afterwards.
	try := func(msg *discordgo.Message) string {
		q.Push(&bus.Event{
			Kind: bus.KindMessage, ChannelID: "2", MessageID: "1",
			Text:   "明天見！",
			Author: bus.Author{ID: "u1", Name: "ami"},
		})
		c.onMessageUpdate(nil, &discordgo.MessageUpdate{Message: msg})
		got, _ := q.Drain(nil)
		if len(got) != 1 {
			t.Fatalf("queue holds %d events after one push, want 1", len(got))
		}
		return got[0].Text
	}

	// The nil case, and the one that used to crash: a pin/flag/thread update carries
	// no edited_timestamp at all, so the field is a nil pointer and the guard has to
	// look before it dereferences. Content rides along, so without the guard the text
	// WOULD have been rewritten -- this is not a case that passes by being empty.
	if got := try(&discordgo.Message{ID: "1", ChannelID: "2", Content: "被釘選了", Author: hum}); got != "明天見！" {
		t.Errorf("an update without edited_timestamp rewrote the text to %q", got)
	}
	if got := try(&discordgo.Message{ID: "1", ChannelID: "2", EditedTimestamp: editStamp(), Author: hum}); got != "明天見！" {
		t.Errorf("an edit whose payload carried no content wiped the text to %q", got)
	}
	if got := try(&discordgo.Message{ID: "9", ChannelID: "2", Content: "無關", EditedTimestamp: editStamp(), Author: hum}); got != "明天見！" {
		t.Errorf("an edit to another message reached into ours: %q", got)
	}
	if got := try(&discordgo.Message{ID: "1", ChannelID: "8", Content: "別頻道", EditedTimestamp: editStamp(), Author: hum}); got != "明天見！" {
		t.Errorf("an edit in another channel reached into ours: %q", got)
	}
	// Control case: here everything really should land, so the cases above cannot be
	// passing merely because the whole path is dead.
	if got := try(&discordgo.Message{ID: "1", ChannelID: "2", Content: "改好了", EditedTimestamp: editStamp(), Author: hum}); got != "改好了" {
		t.Errorf("a plain edit did not land: %q", got)
	}
}
