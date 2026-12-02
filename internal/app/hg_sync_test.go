package app

import (
	"testing"
	"time"

	"douyin/internal/hg"
)

func TestHGProgressUploadKeepsPUGCAsSingleVideo(t *testing.T) {
	acct := &fakeHGAccount{loggedIn: true, account: hg.Account{BizUserID: "1"}}
	a, _ := newHGAuthTestApp(t, acct)
	waitForUploads := func(n int) []hg.CloudProgress {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if ups, _, _ := acct.snapshot(); len(ups) >= n {
				return ups
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %d uploads", n)
			}
			select {
			case fn := <-a.posted:
				fn()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}

	// Opened from search: absent from the cloud history, typed by its detail.
	a.hgSyncProgress(hg.Series{ID: "7300000000000000101", ContentType: hg.ContentTypePUGC}, hg.Episode{ID: "7300000000000000101", Index: 1}, 10*time.Second, time.Minute, true)
	waitForUploads(1)
	// Typed only by its episode listing.
	a.hgSyncProgress(hg.Series{ID: "7300000000000000102"}, hg.Episode{ID: "7300000000000000102", Index: 1, ContentType: hg.ContentTypePUGC}, 10*time.Second, time.Minute, true)
	// A drama stays a series.
	a.hgSyncProgress(hg.Series{ID: "7300000000000000103"}, hg.Episode{ID: "7400000000000000103", Index: 2}, 10*time.Second, time.Minute, true)
	ups := waitForUploads(3)
	for i, want := range []int{hg.BookTypeSingle, hg.BookTypeSingle, 0} {
		if ups[i].BookType != want {
			t.Fatalf("upload %d BookType = %d, want %d", i, ups[i].BookType, want)
		}
	}
}
