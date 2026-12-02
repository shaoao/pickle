package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"image"
	"image/png"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/hg"
)

type fakeHGAccount struct {
	mu        sync.Mutex
	loggedIn  bool
	account   hg.Account
	polls     []hg.QRPollResult
	cancelled []string
	logouts   int

	hist      []hg.CloudProgress
	singleErr error // book_type=4 history fails
	favs      []hg.CloudFavorite
	upcoming  []hg.CloudReservation
	online    []hg.CloudReservation

	uploads   []hg.CloudProgress
	uploadGo  chan struct{} // when set, each upload waits for a value
	favWrites []string
	favErr    error
	reserves  []string
}

func qrPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var testQRImage []byte

func (f *fakeHGAccount) Reconfigure(hg.Config) {}
func (f *fakeHGAccount) LoggedIn() bool        { f.mu.Lock(); defer f.mu.Unlock(); return f.loggedIn }
func (f *fakeHGAccount) CurrentAccount() hg.Account {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.account
}
func (f *fakeHGAccount) Logout() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loggedIn, f.account = false, hg.Account{}
	f.logouts++
	return nil
}
func (f *fakeHGAccount) QRGenerate(context.Context) (hg.QRCode, error) {
	return hg.QRCode{AttemptID: "attempt-1", ImageBytes: testQRImage}, nil
}
func (f *fakeHGAccount) QRPoll(context.Context, string) (hg.QRPollResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.polls) == 0 {
		return hg.QRPollResult{Status: hg.QRWaiting}, nil
	}
	res := f.polls[0]
	f.polls = f.polls[1:]
	return res, nil
}
func (f *fakeHGAccount) QRComplete(context.Context, string) (hg.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loggedIn = true
	f.account = hg.Account{BizUserID: "7001", Name: "追剧达人"}
	return f.account, nil
}
func (f *fakeHGAccount) QRCancel(id string) {
	f.mu.Lock()
	f.cancelled = append(f.cancelled, id)
	f.mu.Unlock()
}
func (f *fakeHGAccount) AccountProfile(context.Context) (hg.Account, error) {
	return f.CurrentAccount(), nil
}
func (f *fakeHGAccount) CloudHistory(_ context.Context, bookType, offset, _ int) (hg.CloudHistoryPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if bookType == hg.BookTypeSingle && f.singleErr != nil {
		return hg.CloudHistoryPage{}, f.singleErr
	}
	if offset > 0 {
		return hg.CloudHistoryPage{NextOffset: offset}, nil
	}
	var items []hg.CloudProgress
	for _, p := range f.hist {
		if cmp.Or(p.BookType, hg.BookTypeSeries) == bookType {
			items = append(items, p)
		}
	}
	return hg.CloudHistoryPage{Items: items, NextOffset: len(items), HasMore: true}, nil
}
func (f *fakeHGAccount) UploadCloudProgress(ctx context.Context, p hg.CloudProgress) error {
	f.mu.Lock()
	f.uploads = append(f.uploads, p)
	gate := f.uploadGo
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	return nil
}
func (f *fakeHGAccount) CloudFavorites(context.Context) ([]hg.CloudFavorite, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.favs), nil
}
func (f *fakeHGAccount) SetCloudFavorite(_ context.Context, id string, add bool) ([]hg.CloudFavorite, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.favWrites = append(f.favWrites, onOff(add, "+", "-")+id)
	if f.favErr != nil {
		return nil, f.favErr
	}
	f.favs = slices.DeleteFunc(f.favs, func(x hg.CloudFavorite) bool { return x.Series.ID == id })
	if add {
		f.favs = append(f.favs, hg.CloudFavorite{Series: hg.Series{ID: id}})
	}
	return slices.Clone(f.favs), nil
}
func (f *fakeHGAccount) CloudReservations(_ context.Context, online bool) ([]hg.CloudReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(onOff(online, f.online, f.upcoming)), nil
}
func (f *fakeHGAccount) CloudReserve(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserves = append(f.reserves, id)
	f.upcoming = append(f.upcoming, hg.CloudReservation{Series: hg.Series{ID: id, Title: "新季"}})
	return nil
}

func (f *fakeHGAccount) snapshot() (uploads []hg.CloudProgress, favWrites []string, cancelled []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.uploads), slices.Clone(f.favWrites), slices.Clone(f.cancelled)
}

func newHGAuthTestApp(t *testing.T, acct *fakeHGAccount) (*app, *ui.Tester) {
	t.Helper()
	testQRImage = qrPNG(t)
	a, tt := newHGTestApp(t, &stubHGService{})
	a.newHGAccount = func(hg.Service) hgAccountAPI { return acct }
	a.switchMode(modeHongguo)
	tt.Frame()
	return a, tt
}

// Signed in, 追剧 is one page: each tab lists this device's and the
// account's entries together, a series once, and logging out leaves only
// this device's.
// A series the phone put in 追剧 shows as 追剧 on the detail page, and taking
// it out there takes it off the account.
func TestHGCloudFavoriteOnDetailPage(t *testing.T) {
	const id = "7300000000000000001"
	acct := &fakeHGAccount{
		loggedIn: true,
		account:  hg.Account{BizUserID: "1"},
		favs:     []hg.CloudFavorite{{Series: hg.Series{ID: id, Title: "手机追的剧"}}},
	}
	a, tt := newHGAuthTestApp(t, acct)
	waitUntil(t, a, tt, "shelf loaded", func() bool { return a.hg.auth.favLoaded })
	a.hgOpenDetail(hg.Series{ID: id, Title: "手机追的剧"})
	tt.Frame()
	if !tt.HasText("已追剧") {
		t.Fatalf("cloud favorite not shown: %q", tt.Texts())
	}
	if err := tt.Click("已追剧"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText("已追剧") {
		t.Fatalf("still 已追剧 after removing: %q", tt.Texts())
	}
	waitUntil(t, a, tt, "removal written", func() bool { _, w, _ := acct.snapshot(); return slices.Equal(w, []string{"-" + id}) })
	if a.hg.hist.IsFavorited(id) || hgIsFavorited(a.hg, id) {
		t.Fatal("series still in 追剧")
	}
}

// Single videos are read after series; when they fail, the series still show.
func TestHGCloudHistoryKeepsSeriesWhenSingleVideosFail(t *testing.T) {
	acct := &fakeHGAccount{
		hist: []hg.CloudProgress{
			{Series: hg.Series{ID: "1"}, EpisodeIndex: 3, UpdatedAt: time.Unix(100, 0)},
			{Series: hg.Series{ID: "2"}, EpisodeIndex: 1, UpdatedAt: time.Unix(200, 0), BookType: hg.BookTypeSingle},
		},
	}
	got, err := hgReadCloudHistory(context.Background(), acct)
	if err != nil || len(got) != 2 || got[0].Series.ID != "2" {
		t.Fatalf("both types = %+v, %v", got, err)
	}
	acct.singleErr = errors.New("boom")
	got, err = hgReadCloudHistory(context.Background(), acct)
	if err != nil || len(got) != 1 || got[0].Series.ID != "1" {
		t.Fatalf("single videos failing = %+v, %v", got, err)
	}
}

func TestHGProgressUploadThrottlesAndCoalesces(t *testing.T) {
	acct := &fakeHGAccount{loggedIn: true, account: hg.Account{BizUserID: "1"}, uploadGo: make(chan struct{})}
	a, _ := newHGAuthTestApp(t, acct)
	series := hg.Series{ID: "7300000000000000001", EpisodeCount: 50}
	ep := hg.Episode{ID: "7400000000000000001", Index: 3}

	a.hgSyncProgress(series, ep, 10*time.Second, time.Minute, true)
	a.hgSyncProgress(series, ep, 12*time.Second, time.Minute, false) // inside 30 s
	a.hgSyncProgress(series, ep, 20*time.Second, time.Minute, true)  // waits behind the first
	a.hgSyncProgress(series, ep, 25*time.Second, time.Minute, true)  // replaces the waiting one
	waitForUploads := func(n int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if ups, _, _ := acct.snapshot(); len(ups) >= n {
				return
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
	waitForUploads(1)
	acct.uploadGo <- struct{}{}
	waitForUploads(2)
	acct.uploadGo <- struct{}{}
	ups, _, _ := acct.snapshot()
	if len(ups) != 2 || ups[0].Position != 10*time.Second || ups[1].Position != 25*time.Second || ups[1].EpisodeIndex != 3 || ups[1].EpisodeCount != 50 {
		t.Fatalf("uploads = %+v", ups)
	}
}

func TestHGFavoriteToggleSyncsAccount(t *testing.T) {
	acct := &fakeHGAccount{loggedIn: true, account: hg.Account{BizUserID: "1"}}
	a, tt := newHGAuthTestApp(t, acct)
	s := hg.Series{ID: "7300000000000000001", Title: "甲"}
	a.hgToggleFavorite(s)
	waitUntil(t, a, tt, "favorite written", func() bool { _, w, _ := acct.snapshot(); return len(w) == 1 })

	acct.mu.Lock()
	acct.favErr = errors.New("收藏暂时未同步，请稍后重试")
	acct.mu.Unlock()
	a.hgToggleFavorite(s)
	waitUntil(t, a, tt, "failure toast", func() bool {
		return tt.HasText("红果账号追剧没同步上：收藏暂时未同步，请稍后重试")
	})
	if _, w, _ := acct.snapshot(); !slices.Equal(w, []string{"+7300000000000000001", "-7300000000000000001"}) {
		t.Fatalf("writes = %v", w)
	}
	if a.hg.hist.IsFavorited(s.ID) {
		t.Fatal("local favorite does not follow the user's toggle")
	}
}
