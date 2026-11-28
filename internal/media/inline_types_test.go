package media

// The format gate (2026-11-28): what we hand over as an MCP content block is
// decided by the bytes, not by the label the CDN put on them, and only the
// formats named in --media-inline-types go over the wire at all. Everything here
// is about that one decision; the size caps and the policy switches have their
// own tests in media_test.go.

import (
	"context"
	"strings"
	"testing"

	"mcp-discord-roleplay/internal/bus"
)

// The fixtures are only as long as a sniffer needs: http.DetectContentType reads
// the first 512 bytes, and its WEBP signature is 14 bytes long, so a "webp file"
// that stops at the fourcc is not recognized at all.
var (
	pngBytes  = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	jpegBytes = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1}
	gifBytes  = []byte("GIF89a\x01\x02\x03\x04\x05\x06\x07\x08")
	webpBytes = []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x02\x00\x00\x00\x00\x00\x00\x00")
	textBytes = []byte("not a picture, a sentence about one")
)

// imgAtt is png()/emojiAtt() for these tests: the content type is the argument,
// because what Discord claims is exactly what is under test.
func imgAtt(id, url, mimeStr string) bus.Attachment {
	return bus.Attachment{
		ID: id, Filename: id, ContentType: mimeStr,
		Kind: bus.KindImage, Size: 999, URL: url,
	}
}

func TestWebpIsNotInlinedByDefault(t *testing.T) {
	c := newCDN(t, webpBytes)
	s := fetcherFor(t, testCfg(t, "-media-image=inline")).NewSession(context.Background())

	h := s.Handle(imgAtt("w1", c.at("/w1"), "image/webp"))
	if h.Media != MediaURL || h.Reason != SkipFormat {
		t.Fatalf("webp = %q/%q, want %q/%q", h.Media, h.Reason, MediaURL, SkipFormat)
	}
	if len(s.Content()) != 0 {
		t.Errorf("a refused format must not leave a content block behind: %d", len(s.Content()))
	}
	if c.count() != 1 {
		t.Errorf("the gate reads bytes, so one fetch is the honest cost: %d", c.count())
	}
}

// The reason the gate exists in two directions: a file Discord labelled webp that
// really is webp is boring, and a file labelled png that is webp is the one that
// costs a session. Both are decided by the bytes.
func TestBytesBeatTheContentType(t *testing.T) {
	srvPNG := newCDN(t, pngBytes)
	srvWEBP := newCDN(t, webpBytes)

	s := fetcherFor(t, testCfg(t, "-media-image=inline")).NewSession(context.Background())
	h := s.Handle(imgAtt("lie1", srvPNG.at("/a.png"), "image/webp")) // webp header, png file
	if h.Media != MediaBase64 {
		t.Fatalf("png bytes under a webp label = %q (reason %q), want %q", h.Media, h.Reason, MediaBase64)
	}
	if got := s.Content()[0].MimeType; got != "image/png" {
		t.Errorf("the block must carry what the bytes are, got %q", got)
	}

	s2 := fetcherFor(t, testCfg(t, "-media-image=inline")).NewSession(context.Background())
	h = s2.Handle(imgAtt("lie2", srvWEBP.at("/b.png"), "image/png")) // png header, webp file
	if h.Media != MediaURL || h.Reason != SkipFormat {
		t.Fatalf("webp bytes under a png label = %q/%q, want %q/%q", h.Media, h.Reason, MediaURL, SkipFormat)
	}
}

func TestUnrecognizedBytesAreNotInlinedOnAnEmptyClaim(t *testing.T) {
	c := newCDN(t, textBytes)
	s := fetcherFor(t, testCfg(t, "-media-image=inline")).NewSession(context.Background())

	if h := s.Handle(imgAtt("u1", c.at("/u1"), "")); h.Media != MediaURL || h.Reason != SkipFormat {
		t.Fatalf("unknown bytes, no content type = %q/%q, want %q/%q", h.Media, h.Reason, MediaURL, SkipFormat)
	}
	// ... but a name that says what it is still counts as a claim, and the second
	// attachment in the same session proves the first did not use up the budget.
	if h := s.Handle(imgAtt("u2.png", c.at("/u2.png"), "")); h.Media != MediaBase64 {
		t.Errorf("bytes we cannot name but a .png extension can = %q (reason %q), want %q", h.Media, h.Reason, MediaBase64)
	}
}

func TestTheListIsWhatTheOperatorSaysItIs(t *testing.T) {
	c := newCDN(t, webpBytes)
	s := fetcherFor(t, testCfg(t, "-media-image=inline", "-media-inline-types=png,jpeg,gif,webp")).NewSession(context.Background())
	if h := s.Handle(imgAtt("w2", c.at("/w2"), "image/webp")); h.Media != MediaBase64 {
		t.Fatalf("webp named in the list = %q (reason %q), want %q", h.Media, h.Reason, MediaBase64)
	}
	if got := s.Content()[0].MimeType; got != "image/webp" {
		t.Errorf("mime = %q, want the sniffed image/webp", got)
	}

	// An empty list is legal and means "no bytes, whatever the policy says".
	c2 := newCDN(t, pngBytes)
	s2 := fetcherFor(t, testCfg(t, "-media-image=inline", "-media-inline-types=")).NewSession(context.Background())
	if h := s2.Handle(imgAtt("p1", c2.at("/p1"), "image/png")); h.Media != MediaURL || h.Reason != SkipFormat {
		t.Fatalf("empty list = %q/%q, want %q/%q", h.Media, h.Reason, MediaURL, SkipFormat)
	}
}

// A subtype entry has to work from both ends: the flag says "jpg", the file is
// image/jpeg, and an older Discord label of image/jpg means the same picture.
func TestSubtypeEntryMatchesEverySpelling(t *testing.T) {
	for _, claimed := range []string{"image/jpeg", "image/jpg", "image/pjpeg", ""} {
		c := newCDN(t, jpegBytes)
		s := fetcherFor(t, testCfg(t, "-media-image=inline", "-media-inline-types=jpg")).NewSession(context.Background())
		h := s.Handle(imgAtt("j", c.at("/j"), claimed))
		if h.Media != MediaBase64 {
			t.Fatalf("jpeg bytes claiming %q = %q (reason %q), want %q", claimed, h.Media, h.Reason, MediaBase64)
		}
		if got := s.Content()[0].MimeType; got != "image/jpeg" {
			t.Errorf("jpeg bytes claiming %q went out as %q, want the canonical image/jpeg", claimed, got)
		}
	}
}

// Where the gate sits in the order matters: it runs after the read and before the
// counters, so a picture refused for its format costs a fetch and no slot, and
// the reason an attachment came back as a URL says which gate it was.
func TestRefusedFormatDoesNotSpendAnInlineSlot(t *testing.T) {
	cw := newCDN(t, webpBytes)
	cp := newCDN(t, pngBytes)
	cfg := testCfg(t, "-media-image=inline", "-inline-max-count=1", "-media-inline-types=png")
	s := fetcherFor(t, cfg).NewSession(context.Background())

	if h := s.Handle(imgAtt("w", cw.at("/w"), "image/webp")); h.Reason != SkipFormat {
		t.Fatalf("first (webp) = reason %q, want %q", h.Reason, SkipFormat)
	}
	if h := s.Handle(imgAtt("p", cp.at("/p"), "image/png")); h.Media != MediaBase64 {
		t.Fatalf("a refused format must not eat the only slot: %q/%q", h.Media, h.Reason)
	}
	if h := s.Handle(imgAtt("w2", cw.at("/w2"), "image/webp")); h.Reason != SkipNoBudget {
		t.Errorf("the slot is spent now, so the budget gate answers first: reason %q, want %q", h.Reason, SkipNoBudget)
	}
}

func TestSaveIsBlindToTheFormatList(t *testing.T) {
	dir := t.TempDir()
	c := newCDN(t, webpBytes)
	s := fetcherFor(t, testCfg(t, "-media-image=save", "-media-out="+dir)).NewSession(context.Background())

	if h := s.Handle(imgAtt("w", c.at("/w"), "image/webp")); h.Media != MediaFile {
		t.Fatalf("save is writing the file for someone else to open, format aside: %q (reason %q)", h.Media, h.Reason)
	}
}

// Audio shares the gate, which is why the default list carries the containers:
// a deployment that turned --media-audio=inline on should not have to discover a
// second flag to make it work.
func TestAudioStillInlinesUnderTheDefaultList(t *testing.T) {
	c := newCDN(t, []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00OpusHead"))
	s := fetcherFor(t, testCfg(t, "-media-audio=inline")).NewSession(context.Background())

	a := imgAtt("v1", c.at("/v1"), "audio/ogg")
	a.Kind, a.Filename = bus.KindAudio, "voice.ogg"
	if h := s.Handle(a); h.Media != MediaBase64 {
		t.Fatalf("voice message = %q (reason %q), want %q", h.Media, h.Reason, MediaBase64)
	}
	if got := s.Content()[0].Type; got != "audio" {
		t.Errorf("audio must become an audio block, got %q", got)
	}
}

func TestPickMIMEPrefersTheBytes(t *testing.T) {
	cases := []struct {
		name     string
		raw      []byte
		att      bus.Attachment
		want     string
		fromByte bool
	}{
		{"png bytes, webp label", pngBytes, bus.Attachment{ContentType: "image/webp"}, "image/png", true},
		{"webp bytes, png label", webpBytes, bus.Attachment{ContentType: "image/png"}, "image/webp", true},
		{"gif bytes, jpeg label", gifBytes, bus.Attachment{ContentType: "image/jpeg"}, "image/gif", true},
		{"unrecognized, label wins", textBytes, bus.Attachment{ContentType: "image/gif"}, "image/gif", false},
		{"unrecognized, octet-stream is no label", textBytes,
			bus.Attachment{ContentType: "application/octet-stream", Filename: "x.bmp"}, "image/bmp", false},
		{"nothing at all", nil, bus.Attachment{}, "application/octet-stream", false},
		{"label with parameters", textBytes, bus.Attachment{ContentType: "Image/PNG; charset=binary"}, "image/png", false},
	}
	for _, tc := range cases {
		got, fromBytes := pickMIME(tc.att, tc.raw)
		if got != tc.want || fromBytes != tc.fromByte {
			t.Errorf("%s: pickMIME = %q/%v, want %q/%v", tc.name, got, fromBytes, tc.want, tc.fromByte)
		}
	}
}

// The list comparison is the other half of the same promise: what we sniff and
// what the operator typed are folded the same way before they meet.
func TestConfigListMatchesWhatWeSniff(t *testing.T) {
	cfg := testCfg(t)
	for _, tc := range []struct {
		mime string
		want bool
	}{
		{"image/png", true}, {"png", true}, {"image/jpeg", true}, {"image/jpg", true},
		{"image/gif", true}, {"image/webp", false}, {"image/heic", false}, {"image/bmp", false},
		{"audio/ogg", true}, {"application/ogg", true}, {"audio/opus", true}, {"audio/mpeg", true},
		{"video/mp4", false}, {"application/octet-stream", false}, {"", false},
	} {
		if got := cfg.AllowsInlineMime(tc.mime); got != tc.want {
			t.Errorf("AllowsInlineMime(%q) = %v, want %v", tc.mime, got, tc.want)
		}
	}
	if strings.Contains(strings.Join(cfg.MediaInlineTypes, ","), "webp") {
		t.Errorf("webp must not be in the default list: %v", cfg.MediaInlineTypes)
	}
}
