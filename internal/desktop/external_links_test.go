package desktop

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"goim/internal/buildinfo"
)

// The tests open links on the UI thread, where a click has opened its link by the
// time it returns. The tests of the background opener ask for it.
func TestMain(m *testing.M) {
	openLinksInBackground = false
	os.Exit(m.Run())
}

func setOpenLinksInBackground(t *testing.T, background bool) {
	t.Helper()
	saved := openLinksInBackground
	openLinksInBackground = background
	t.Cleanup(func() {
		linkOpens.Wait()
		openLinksInBackground = saved
	})
}

func replaceExternalURL(t *testing.T, open func(string) error) {
	t.Helper()
	saved := openExternalURL
	openExternalURL = open
	t.Cleanup(func() {
		linkOpens.Wait()
		openExternalURL = saved
	})
}

// On Linux the GitHub button opens the repository off the UI thread: the window
// keeps working while the browser starts, and a failure still shows its notice.
func TestTitleGitHubOpensInTheBackground(t *testing.T) {
	setOpenLinksInBackground(t, true)
	release, started := make(chan struct{}), make(chan string, 1)
	unblock := sync.OnceFunc(func() { close(release) })
	replaceExternalURL(t, func(target string) error {
		started <- target
		<-release
		return errors.New("no browser")
	})
	t.Cleanup(unblock)
	h := newShellTestHarness(t, shellTestState(t))
	h.clickID(h.ui.ids.titleGitHub)
	select {
	case target := <-started:
		if target != buildinfo.RepositoryURL {
			t.Fatalf("opened %q", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the repository was not opened")
	}
	h.clickID(h.ui.ids.navContacts)
	if h.ui.section != sectionContacts {
		t.Fatal("the window stopped handling input while the browser was starting")
	}
	unblock()
	linkOpens.Wait()
	h.waitFor(func() bool { return h.ui.toasts[0].message.Title == "无法打开链接" })
	if h.ui.toasts[0].message.Description != "no browser" {
		t.Fatalf("notice = %+v", h.ui.toasts[0].message)
	}
}
