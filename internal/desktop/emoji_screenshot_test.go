package desktop

import (
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vivaui/viva/gfx"
	vivaheadless "github.com/vivaui/viva/headless"
)

// TestEmojiScreenshotQA writes the group chat with emoji in a message of its own,
// in a message with text and in the draft, then with the emoji picker open, whose
// pictures have the colors the emoji in the text should have. On Linux run it on a
// desktop that asks for subpixel text, where emoji drawn as text lost their colors.
// It logs the average color of the emoji in each place.
func TestEmojiScreenshotQA(t *testing.T) {
	directory := os.Getenv("GOIM_EMOJI_QA_SCREENSHOTS")
	if directory == "" {
		t.Skip("set GOIM_EMOJI_QA_SCREENSHOTS to write emoji screenshots")
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	defer registerEmojiFallback()()
	state := shellTestState(t)
	state.Settings.Theme = "light"
	state.Settings.RecentEmoji = []string{"🥳", "🌹", "👍", "😂"}
	state.Messages[0].Text = "🥳🌹👍"
	state.Messages[1].Text = "收到🥳，马上核对 👍😂"
	u := New(newShellTestBackend(state))
	defer u.Close()
	u.selectConversation("conv-group")
	u.insertChatText("好的😂👍🌹")
	config := chatSurfaceConfig(u)
	config.Width, config.Height = 1000, 680
	const scale = 1
	session, err := vivaheadless.Open(config, nil, vivaheadless.Options{Scale: scale})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	hit := func(id gfx.ID) gfx.Rect {
		t.Helper()
		found, ok := findSessionHit(session.Snapshot().Hits, id)
		if !ok {
			t.Fatalf("control %v is not on screen", id)
		}
		return found.Bounds
	}
	click := func(id gfx.ID) {
		t.Helper()
		bounds := hit(id)
		if err := session.Click(bounds.X+bounds.Width/2, bounds.Y+bounds.Height/2); err != nil {
			t.Fatal(err)
		}
	}
	shot := func(name string) *image.RGBA {
		t.Helper()
		if err := session.Wait(500 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		picture, err := session.Image()
		if err != nil {
			t.Fatal(err)
		}
		writeQAScreenshot(t, filepath.Join(directory, name+".png"), picture)
		return picture
	}
	if err := session.Wait(200 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	click(u.ids.sidebarSearch)
	chat := shot("chat")
	emojiMessage, textMessage, draft := hit(u.messageIDs["message-1"]), hit(u.messageIDs["message-2"]), hit(u.ids.chatEditorField)
	writeQAScreenshot(t, filepath.Join(directory, "chat-crop.png"), screenshotRegion(chat, unionRect(emojiMessage, textMessage, draft), scale, 12))
	click(u.ids.chatEmoji)
	picker := shot("picker")
	panel := gfx.Rect{X: u.emojiPanel.X, Y: u.emojiPanel.Y, Width: u.emojiPanel.Width, Height: u.emojiPanel.Height}
	writeQAScreenshot(t, filepath.Join(directory, "picker-crop.png"), screenshotRegion(picker, unionRect(panel, draft), scale, 12))
	for _, place := range []struct {
		name    string
		picture *image.RGBA
		region  gfx.Rect
	}{
		{"message of emoji 🥳🌹👍", chat, emojiMessage},
		{"draft 好的😂👍🌹", chat, draft},
		{"picker 🥳 (picture)", picker, hit(u.emojiRecentIDs["party"])},
	} {
		red, green, blue, count := emojiTint(screenshotRegion(place.picture, place.region, scale, 0))
		t.Logf("%s: average emoji color rgb(%d,%d,%d) over %d pixels", place.name, red, green, blue, count)
	}
}

func writeQAScreenshot(t *testing.T, path string, picture image.Image) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, picture); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func unionRect(first gfx.Rect, rest ...gfx.Rect) gfx.Rect {
	left, top, right, bottom := first.X, first.Y, first.X+first.Width, first.Y+first.Height
	for _, other := range rest {
		left, top = min(left, other.X), min(top, other.Y)
		right, bottom = max(right, other.X+other.Width), max(bottom, other.Y+other.Height)
	}
	return gfx.Rect{X: left, Y: top, Width: right - left, Height: bottom - top}
}

// screenshotRegion is the part of a screenshot taken at scale that shows region,
// with margin logical pixels around it.
func screenshotRegion(picture *image.RGBA, region gfx.Rect, scale, margin float32) image.Image {
	bounds := image.Rect(
		int((region.X-margin)*scale), int((region.Y-margin)*scale),
		int((region.X+region.Width+margin)*scale+0.5), int((region.Y+region.Height+margin)*scale+0.5),
	).Intersect(picture.Bounds())
	return picture.SubImage(bounds)
}

// emojiTint is the average color of the strongly colored pixels of a picture,
// which in a bubble or the composer are the emoji's: text and backgrounds there
// are gray.
func emojiTint(picture image.Image) (red, green, blue, count int) {
	bounds := picture.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, _ := picture.At(x, y).RGBA()
			r8, g8, b8 := int(r>>8), int(g>>8), int(b>>8)
			if max(r8, g8, b8)-min(r8, g8, b8) < 60 {
				continue
			}
			red, green, blue, count = red+r8, green+g8, blue+b8, count+1
		}
	}
	if count > 0 {
		red, green, blue = red/count, green/count, blue/count
	}
	return red, green, blue, count
}
