package desktop

import (
	"runtime"
	"sync"

	"github.com/vivaui/viva/app"
	"github.com/vivaui/viva/gfx"
)

// openLinksInBackground opens links off the UI thread. On Linux app.OpenURL runs
// xdg-open, which can take a second to hand the link to a browser it has to start.
// Windows and macOS hand the URL to the system and return at once; they open on the
// UI thread, where ShellExecute has the COM apartment it expects.
var openLinksInBackground = runtime.GOOS == "linux"

// openExternalURL opens a link in the default browser.
var openExternalURL = app.OpenURL

// linkOpens counts the links still opening in the background, so a test can wait
// for them.
var linkOpens sync.WaitGroup

// anyGoroutine runs a failure report where the link was opened, for a report that
// any goroutine may make.
func anyGoroutine(report func()) { report() }

// openLink opens target in the default browser after the event pass. A failure is
// passed to failed on the UI thread: directly when the link opened there, through
// post when it opened in the background. A nil post drops a background failure.
func openLink(c *gfx.Canvas, target string, post func(func()), failed func(error)) {
	if !openLinksInBackground {
		c.AfterPaint(func() {
			if err := openExternalURL(target); err != nil {
				failed(err)
			}
		})
		return
	}
	linkOpens.Add(1)
	go func() {
		defer linkOpens.Done()
		if err := openExternalURL(target); err != nil && post != nil {
			post(func() { failed(err) })
		}
	}()
}
