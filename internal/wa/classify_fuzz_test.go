package wa

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// knownExts is the set of file extensions extFromMime can return for a
// recognised mime type (i.e. excluding the caller-supplied fallback). The
// fuzz target uses this to assert that any non-fallback return is a value the
// function is actually allowed to produce.
var knownExts = map[string]bool{
	".jpg":  true,
	".png":  true,
	".webp": true,
	".gif":  true,
	".mp4":  true,
	".webm": true,
	".mov":  true,
	".ogg":  true,
	".mp3":  true,
	".m4a":  true,
}

// FuzzExtFromMime fuzzes extFromMime with arbitrary mime strings (and an
// arbitrary fallback). The seed corpus mirrors the cases in TestExtFromMime,
// covering the tricky paths: case-insensitivity, "; param" stripping, the
// "audio/ogg; codecs=opus" literal switch arm, unknown -> fallback, and the
// empty-string input.
//
// Invariants asserted (true of the current implementation, per its body):
//   - never panics on any input;
//   - the result is ALWAYS either the supplied fallback or one of the known
//     extensions — it never invents some other string;
//   - it never returns "" when the fallback is non-empty (an unknown mime
//     must degrade to the fallback, not to empty);
//   - determinism: calling it twice with the same args yields the same result.
//
// Note: an empty return is NOT inherently a bug here — extFromMime legitimately
// returns the fallback for unknown mimes, and the fallback may itself be "".
// So we only flag empty as wrong when a non-empty fallback was supplied.
func FuzzExtFromMime(f *testing.F) {
	seeds := []struct {
		mime, fallback string
	}{
		{"image/jpeg", ".jpg"},
		{"IMAGE/JPEG", ".jpg"},                // case-insensitive
		{"image/jpeg; charset=utf-8", ".jpg"}, // param stripping
		{"image/png", ".jpg"},
		{"image/webp", ".jpg"},
		{"image/gif", ".jpg"},
		{"video/mp4", ".mp4"},
		{"video/webm", ".mp4"},
		{"video/quicktime", ".mp4"},
		{"audio/ogg", ".bin"},
		{"audio/ogg; codecs=opus", ".bin"},
		{"audio/mpeg", ".bin"},
		{"audio/mp3", ".bin"},
		{"audio/mp4", ".bin"},
		{"audio/aac", ".bin"},
		{"application/unknown", ".bin"}, // fallback path
		{"", ".jpg"},                    // empty -> fallback
		{"  image/jpeg  ;x", ".jpg"},    // surrounding whitespace + param
		{";", ".bin"},                   // leading separator only
		{"image/jpeg", ""},              // empty fallback, known mime
		{"application/unknown", ""},     // empty fallback, unknown mime
	}
	for _, s := range seeds {
		f.Add(s.mime, s.fallback)
	}

	f.Fuzz(func(t *testing.T, mime, fallback string) {
		got := extFromMime(mime, fallback)

		// Result must be a value the function is allowed to produce.
		if got != fallback && !knownExts[got] {
			t.Fatalf("extFromMime(%q, %q) = %q: not the fallback and not a known extension", mime, fallback, got)
		}

		// An unknown/garbage mime must degrade to the (possibly empty)
		// fallback rather than to empty when a real fallback was given.
		if fallback != "" && got == "" {
			t.Fatalf("extFromMime(%q, %q) returned empty despite non-empty fallback", mime, fallback)
		}

		// Determinism: pure function, no hidden state.
		if again := extFromMime(mime, fallback); again != got {
			t.Fatalf("extFromMime(%q, %q) not deterministic: %q vs %q", mime, fallback, got, again)
		}

		// Cross-check the documented normalisation contract: lowering the
		// case and stripping a trailing "; param" must not change the
		// result, since the function does exactly that internally.
		norm := strings.ToLower(mime)
		if i := strings.IndexByte(norm, ';'); i >= 0 {
			norm = strings.TrimSpace(norm[:i])
		}
		if normGot := extFromMime(norm, fallback); normGot != got {
			t.Fatalf("normalisation mismatch: extFromMime(%q,%q)=%q but extFromMime(%q,%q)=%q",
				mime, fallback, got, norm, fallback, normGot)
		}
	})
}

// FuzzClassify fuzzes classify. classify takes a *waE2E.Message rather than a
// primitive, so the fuzzer drives a small set of primitive inputs (a selector
// choosing which message shape to build, plus caption/mime/text payloads) and
// constructs the message from them. This exercises the image / video /
// conversation / extended-text / empty / nil branches with arbitrary string
// content in the fields classify reads.
//
// Invariants asserted:
//   - never panics on any constructed (or nil) message;
//   - kind is always one of the four valid contentKind values;
//   - kind.String() is never "" — every kind has a label (a missing label
//     would be an unexpected empty return);
//   - caption and mime are only ever non-empty for image/video kinds; text and
//     none kinds must report empty caption/mime (matches the unit tests).
func FuzzClassify(f *testing.F) {
	// Seeds mirror the shapes in classify_test.go: image, video,
	// conversation text, extended text, empty, plus a couple of edge payloads.
	// selector: 0=image 1=video 2=conversation 3=extended-text 4=empty 5=nil
	f.Add(uint8(0), "image/jpeg", "at the beach", "")
	f.Add(uint8(1), "video/mp4", "clip", "")
	f.Add(uint8(2), "", "", "plain text")
	f.Add(uint8(3), "", "", "fancy")
	f.Add(uint8(4), "", "", "")
	f.Add(uint8(5), "", "", "")
	f.Add(uint8(0), "image/jpeg; charset=utf-8", "", "")
	f.Add(uint8(2), "", "", "")    // conversation with empty text -> kindNone
	f.Add(uint8(0), "", "cap", "") // image with empty mime but a caption

	f.Fuzz(func(t *testing.T, selector uint8, mime, caption, text string) {
		msg := buildMessage(selector, mime, caption, text)

		kind, gotCaption, gotMime := classify(msg)

		switch kind {
		case kindNone, kindImage, kindVideo, kindText:
			// valid
		default:
			t.Fatalf("classify returned out-of-range kind %d (selector=%d)", kind, selector)
		}

		if label := kind.String(); label == "" {
			t.Fatalf("kind %d has empty String() label", kind)
		}

		switch kind {
		case kindText, kindNone:
			if gotCaption != "" || gotMime != "" {
				t.Fatalf("kind %v should carry no caption/mime, got caption=%q mime=%q", kind, gotCaption, gotMime)
			}
		}
	})
}

// buildMessage constructs a *waE2E.Message from primitive fuzz inputs so the
// fuzzer can explore classify's branches. selector chooses the message shape.
func buildMessage(selector uint8, mime, caption, text string) *waE2E.Message {
	switch selector % 6 {
	case 0:
		return &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Mimetype: proto.String(mime),
				Caption:  proto.String(caption),
			},
		}
	case 1:
		return &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				Mimetype: proto.String(mime),
				Caption:  proto.String(caption),
			},
		}
	case 2:
		return &waE2E.Message{Conversation: proto.String(text)}
	case 3:
		return &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String(text),
			},
		}
	case 4:
		return &waE2E.Message{}
	default:
		return nil
	}
}
