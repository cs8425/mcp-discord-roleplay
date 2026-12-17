// settings_test.go covers the block of routing.json that is allowed to change under
// a running process: five numbers, each of which the live code re-reads per call.

package config

import "testing"

func settingsFile(t *testing.T, settings string) *Routing {
	t.Helper()
	body := `{"targets":[{"alias":"a","id":"channel:1112223334445556"}]`
	if settings != "" {
		body += `,"settings":` + settings
	}
	r, err := LoadRouting(writeRoutingFile(t, body+`}`))
	if err != nil {
		t.Fatalf("LoadRouting(%s): %v", settings, err)
	}
	return r
}

func TestLoadRoutingSettings(t *testing.T) {
	r := settingsFile(t, `{
	  "poll_settle_ms": 800,
	  "poll_max_bytes": 8192,
	  "reply_max_bytes": 40,
	  "history_max_bytes": 4000,
	  "channels_max_bytes": 6000
	}`)
	if r.Settings == nil {
		t.Fatal("the settings block was lost")
	}
	s := r.Settings
	for _, c := range []struct {
		name string
		got  *int
		want int
	}{
		{"poll_settle_ms", s.PollSettleMS, 800},
		{"poll_max_bytes", s.PollMaxBytes, 8192},
		{"reply_max_bytes", s.ReplyMaxBytes, 40},
		{"history_max_bytes", s.HistoryMaxBytes, 4000},
		{"channels_max_bytes", s.ChannelsMaxBytes, 6000},
	} {
		if c.got == nil {
			t.Errorf("%s absent from the parsed block", c.name)
			continue
		}
		if *c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, *c.got, c.want)
		}
	}

	// Absent is different from empty: the block stays nil and the flags answer.
	if r := settingsFile(t, ""); r.Settings != nil {
		t.Fatalf("no settings block must stay nil, got %+v", r.Settings)
	}
	// An empty block is legal and overrides nothing.
	if r := settingsFile(t, "{}"); r.Settings == nil {
		t.Fatal("an empty settings block disappeared")
	}
}

func TestLoadRoutingSettingsRejectsBadValues(t *testing.T) {
	// A misspelled key must not pass as "not written"; a negative wait is meaningless;
	// a minute is the ceiling because longer is just a stuck poll; a zero poll budget
	// cannot hold one message so it is a typo, not a switch; -1 is what "no cap" means
	// for the others, so -2 is out of range; and a string is not a number.
	for _, settings := range []string{
		`{"poll_settle":1}`,
		`{"poll_settle_ms":-1}`,
		`{"poll_settle_ms":70000}`,
		`{"poll_max_bytes":0}`,
		`{"history_max_bytes":-2}`,
		`{"channels_max_bytes":"x"}`,
	} {
		if r := settingsFileOK(t, settings); r != nil {
			t.Errorf("settings %s was accepted, want it refused", settings)
		}
	}
}

// settingsFileOK is settingsFile for the cases that must FAIL to load: it returns
// nil when the file was rejected, which is the answer being asserted.
func settingsFileOK(t *testing.T, settings string) *Routing {
	t.Helper()
	body := `{"targets":[{"alias":"a","id":"channel:1112223334445556"}],"settings":` + settings + `}`
	r, err := LoadRouting(writeRoutingFile(t, body))
	if err != nil {
		return nil
	}
	return r
}

func TestTuningOverlay(t *testing.T) {
	cfg := &Config{
		PollSettleMS:     1200,
		PollMaxBytes:     4096,
		ReplyMaxBytes:    80,
		HistoryMaxBytes:  2000,
		ChannelsMaxBytes: 3000,
	}
	want := Tuning{
		PollSettleMS:     1200,
		PollMaxBytes:     4096,
		ReplyMaxBytes:    80,
		HistoryMaxBytes:  2000,
		ChannelsMaxBytes: 3000,
	}
	// No block at all: the startup values, untouched.
	if got := cfg.Tuning(nil); got != want {
		t.Fatalf("Tuning(nil) = %+v, want %+v", got, want)
	}
	// A block that says nothing: still the startup values.
	if got := cfg.Tuning(&Settings{}); got != want {
		t.Fatalf("Tuning(empty) = %+v, want %+v", got, want)
	}
	// A block that says one thing: only that one thing moves.
	// The point of the pointers is that writing 0 means "off" and leaving a key out
	// means "whatever the flag said" -- they cannot be confused.
	off, tiny := 0, 512
	got := cfg.Tuning(&Settings{PollSettleMS: &off, PollMaxBytes: &tiny})
	want.PollSettleMS, want.PollMaxBytes = 0, 512
	if got != want {
		t.Fatalf("Tuning(overlay) = %+v, want %+v", got, want)
	}
}
