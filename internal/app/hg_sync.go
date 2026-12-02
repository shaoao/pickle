package app

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/hg"
)

const (
	hgCloudUploadInterval = 30 * time.Second
	hgCloudUploadMinDelta = 5 * time.Second
	hgCloudHistoryPage    = 100
	hgCloudHistoryCap     = 2000
)

var hgQRPollInterval = 2 * time.Second

// hgAccountAPI is what MyHongguo needs from the signed-in account side;
// *hg.AccountService implements it.
type hgAccountAPI interface {
	Reconfigure(cfg hg.Config)
	LoggedIn() bool
	CurrentAccount() hg.Account
	Logout() error
	QRGenerate(ctx context.Context) (hg.QRCode, error)
	QRPoll(ctx context.Context, attemptID string) (hg.QRPollResult, error)
	QRComplete(ctx context.Context, attemptID string) (hg.Account, error)
	QRCancel(attemptID string)
	AccountProfile(ctx context.Context) (hg.Account, error)
	CloudHistory(ctx context.Context, bookType, offset, limit int) (hg.CloudHistoryPage, error)
	UploadCloudProgress(ctx context.Context, p hg.CloudProgress) error
	CloudFavorites(ctx context.Context) ([]hg.CloudFavorite, error)
	SetCloudFavorite(ctx context.Context, seriesID string, add bool) ([]hg.CloudFavorite, error)
	CloudReservations(ctx context.Context, online bool) ([]hg.CloudReservation, error)
	CloudReserve(ctx context.Context, seriesID string) error
}

// hgAuth is the signed-in account state. Logout replaces it wholesale, so
// the cloud caches go with the account and gen moves on.
type hgAuth struct {
	api      hgAccountAPI
	checked  bool
	gen      int
	signedIn bool
	account  hg.Account

	loginOpen   bool
	accountOpen bool
	qrID        string
	qrBmp       *ui.Bitmap
	qrStatus    hg.QRStatus
	qrMsg       string
	qrErr       string
	qrLoading   bool
	qrGen       int
	qrCancel    context.CancelFunc

	profileLoading bool
	profileErr     string
	hist           []hg.CloudProgress
	histBy         map[string]hg.CloudProgress
	histLoaded     bool
	histLoading    bool
	histErr        string
	favs           []hg.CloudFavorite
	favLoaded      bool
	favLoading     bool
	favErr         string
	resvOnline     []hg.CloudReservation
	resvUpcoming   []hg.CloudReservation
	resvLoaded     bool
	resvLoading    bool
	resvErr        string
	reserveBusy    map[string]bool

	upBusy    bool
	upPending *hg.CloudProgress
	upCancel  context.CancelFunc
	upLastAt  time.Time
	upLastPos time.Duration
	upLastEp  string
}

// hgAccount returns the account service, creating it on first use. It is
// nil when the service cannot hold an account (no profile directory).
func (a *app) hgAccount() hgAccountAPI {
	h := a.hg
	if h == nil || h.svc == nil {
		return nil
	}
	if h.auth.api == nil {
		if a.newHGAccount != nil {
			h.auth.api = a.newHGAccount(h.svc)
		} else if c, ok := h.svc.(*hg.Client); ok && h.cfg.ProfileDir != "" {
			h.auth.api = hg.NewAccountService(c)
		}
	}
	return h.auth.api
}

// hgCheckAuth restores a saved session once per app run and refreshes the
// account's cloud data behind it.
func (a *app) hgCheckAuth() {
	h := a.hg
	if h == nil || h.auth.checked {
		return
	}
	api := a.hgAccount()
	if api == nil {
		return
	}
	h.auth.checked = true
	h.auth.signedIn = api.LoggedIn()
	h.auth.account = api.CurrentAccount()
	if h.auth.signedIn {
		a.hgRefreshCloud()
	}
}

// hgRefreshCloud rereads the profile, history, shelf and reservations of the
// signed-in account. Each part skips while its last read is in flight.
func (a *app) hgRefreshCloud() {
	h := a.hg
	if h == nil || h.auth.api == nil || !h.auth.signedIn {
		return
	}
	au, api, gen := &h.auth, h.auth.api, h.auth.gen
	stale := func() bool { return a.hg != h || h.auth.gen != gen }
	if !au.profileLoading {
		au.profileLoading = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), hgRequestTimeout)
			acc, err := api.AccountProfile(ctx)
			cancel()
			a.post(func() {
				if stale() {
					return
				}
				au.profileLoading = false
				au.profileErr = errText(err)
				if err == nil {
					au.account = acc
				}
			})
		}()
	}
	if !au.histLoading {
		au.histLoading = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*hgRequestTimeout)
			items, err := hgReadCloudHistory(ctx, api)
			cancel()
			a.post(func() {
				if stale() {
					return
				}
				au.histLoading = false
				au.histErr = errText(err)
				if err == nil {
					au.setCloudHistory(items)
				}
			})
		}()
	}
	if !au.favLoading {
		au.favLoading = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), hgRequestTimeout)
			favs, err := api.CloudFavorites(ctx)
			cancel()
			a.post(func() {
				if stale() {
					return
				}
				au.favLoading = false
				au.favErr = errText(err)
				if err == nil {
					au.favs, au.favLoaded = favs, true
				}
			})
		}()
	}
	if !au.resvLoading {
		au.resvLoading = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), hgRequestTimeout)
			upcoming, err := api.CloudReservations(ctx, false)
			var online []hg.CloudReservation
			if err == nil {
				online, err = api.CloudReservations(ctx, true)
			}
			cancel()
			a.post(func() {
				if stale() {
					return
				}
				au.resvLoading = false
				au.resvErr = errText(err)
				if err == nil {
					au.resvUpcoming, au.resvOnline, au.resvLoaded = upcoming, online, true
					a.hgApplyCloudOnlineReservations(h, online)
				}
			})
		}()
	}
}

// hgReadCloudHistory pages through the account's history of series, then of
// single videos; the newest row of a series wins. Single videos are extra:
// when they fail to load, the series still count.
func hgReadCloudHistory(ctx context.Context, api hgAccountAPI) ([]hg.CloudProgress, error) {
	var out []hg.CloudProgress
	at := map[string]int{}
	for _, bookType := range []int{hg.BookTypeSeries, hg.BookTypeSingle} {
		read := 0
		for offset := 0; read < hgCloudHistoryCap; {
			page, err := api.CloudHistory(ctx, bookType, offset, hgCloudHistoryPage)
			if err != nil {
				if bookType == hg.BookTypeSeries && read == 0 {
					return nil, err
				}
				break
			}
			read += len(page.Items)
			for _, p := range page.Items {
				if i, ok := at[p.Series.ID]; !ok {
					at[p.Series.ID] = len(out)
					out = append(out, p)
				} else if p.UpdatedAt.After(out[i].UpdatedAt) {
					out[i] = p
				}
			}
			if !page.HasMore || page.NextOffset <= offset {
				break
			}
			offset = page.NextOffset
		}
	}
	slices.SortStableFunc(out, func(x, y hg.CloudProgress) int { return y.UpdatedAt.Compare(x.UpdatedAt) })
	return out, nil
}

func (au *hgAuth) setCloudHistory(items []hg.CloudProgress) {
	au.hist, au.histLoaded = items, true
	au.histBy = make(map[string]hg.CloudProgress, len(items))
	for _, p := range items {
		au.histBy[p.Series.ID] = p
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// hgLogout drops the session and everything read under it.
func (a *app) hgLogout() {
	h := a.hg
	if h == nil || h.auth.api == nil {
		return
	}
	a.hgCloseLogin()
	if h.auth.upCancel != nil {
		h.auth.upCancel()
	}
	err := h.auth.api.Logout()
	h.auth = hgAuth{api: h.auth.api, checked: true, gen: h.auth.gen + 1}
	if err != nil {
		a.toast = "红果账号退出时没能删除登录文件：" + err.Error()
		return
	}
	a.toast = "已退出红果账号"
}

// hgMergedProgress is where a series resumes: the newer of this device's
// record and the account's, this device winning a tie.
func hgMergedProgress(h *hgApp, seriesID string) (hg.WatchEntry, bool) {
	var local hg.WatchEntry
	hasLocal := false
	if h.hist != nil {
		local, hasLocal = h.hist.Get(seriesID)
	}
	cloud, hasCloud := h.auth.histBy[seriesID]
	if !hasCloud || cloud.EpisodeIndex <= 0 || (hasLocal && !cloud.UpdatedAt.After(local.UpdatedAt)) {
		return local, hasLocal
	}
	e := local
	e.SeriesID = seriesID
	e.Title = hgFirstNonEmpty(local.Title, cloud.Series.Title)
	e.CoverURL = hgFirstNonEmpty(local.CoverURL, cloud.Series.CoverURL)
	if e.EpisodeCount == 0 {
		e.EpisodeCount = cloud.EpisodeCount
	}
	e.EpisodeID, e.EpisodeIndex, e.Position, e.UpdatedAt = cloud.EpisodeID, cloud.EpisodeIndex, cloud.Position, cloud.UpdatedAt
	e.Positions = maps.Clone(local.Positions)
	if cloud.EpisodeID != "" {
		if e.Positions == nil {
			e.Positions = map[string]time.Duration{}
		}
		e.Positions[cloud.EpisodeID] = cloud.Position
	}
	return e, true
}

// hgTrackEntry is one card of 追剧's 我的追剧 or 最近观看: what this device
// and the signed-in account know of a series, merged. Neither side's store
// changes; the merge is redone each frame.
type hgTrackEntry struct {
	hg.WatchEntry
	InLocal, InCloud bool
}

func (e *hgTrackEntry) fill(s hg.Series) {
	e.Title = hgFirstNonEmpty(e.Title, s.Title)
	e.CoverURL = hgFirstNonEmpty(e.CoverURL, s.CoverURL)
	if e.EpisodeCount == 0 {
		e.EpisodeCount = s.EpisodeCount
	}
}

func (e hgTrackEntry) series() hg.Series {
	return hg.Series{ID: e.SeriesID, Title: e.Title, CoverURL: e.CoverURL, EpisodeCount: e.EpisodeCount}
}

func hgSortTrack(out []hgTrackEntry) {
	slices.SortStableFunc(out, func(x, y hgTrackEntry) int { return y.UpdatedAt.Compare(x.UpdatedAt) })
}

// hgMergedFavorites is 我的追剧: this device's favorites and, signed in, the
// account's shelf, each with where it resumes.
func hgMergedFavorites(h *hgApp) []hgTrackEntry {
	var out []hgTrackEntry
	at := map[string]int{}
	if h.hist != nil {
		for _, f := range h.hist.Favorites() {
			e, _ := hgMergedProgress(h, f.SeriesID)
			at[f.SeriesID] = len(out)
			out = append(out, hgTrackEntry{WatchEntry: e, InLocal: true})
		}
	}
	if h.auth.signedIn {
		for _, f := range h.auth.favs {
			i, ok := at[f.Series.ID]
			if !ok {
				e, _ := hgMergedProgress(h, f.Series.ID)
				e.SeriesID = f.Series.ID
				i = len(out)
				at[f.Series.ID] = i
				out = append(out, hgTrackEntry{WatchEntry: e})
			}
			out[i].InCloud = true
			out[i].fill(f.Series)
			if f.CollectedAt.After(out[i].UpdatedAt) {
				out[i].UpdatedAt = f.CollectedAt
			}
		}
	}
	hgSortTrack(out)
	return out
}

// hgMergedHistory is 最近观看: this device's history and, signed in, the
// account's, one card a series at its newer record.
func hgMergedHistory(h *hgApp) []hgTrackEntry {
	var out []hgTrackEntry
	at := map[string]int{}
	if h.hist != nil {
		for _, e := range h.hist.Recent() {
			at[e.SeriesID] = len(out)
			out = append(out, hgTrackEntry{WatchEntry: e, InLocal: true})
		}
	}
	if h.auth.signedIn {
		for _, p := range h.auth.hist {
			i, ok := at[p.Series.ID]
			if ok {
				e, _ := hgMergedProgress(h, p.Series.ID)
				out[i].EpisodeID, out[i].EpisodeIndex, out[i].Position, out[i].UpdatedAt = e.EpisodeID, e.EpisodeIndex, e.Position, e.UpdatedAt
			} else {
				i = len(out)
				at[p.Series.ID] = i
				out = append(out, hgTrackEntry{WatchEntry: hg.WatchEntry{
					SeriesID:     p.Series.ID,
					EpisodeID:    p.EpisodeID,
					EpisodeIndex: p.EpisodeIndex,
					Position:     p.Position,
					UpdatedAt:    p.UpdatedAt,
					EpisodeCount: p.EpisodeCount,
				}})
			}
			out[i].InCloud = true
			out[i].fill(p.Series)
		}
	}
	hgSortTrack(out)
	return out
}

// hgReservation is one card of 我的预约: a reservation on this device, in
// the account, or both.
type hgReservation struct {
	Series           hg.Series
	SeasonLabel      string
	InLocal, InCloud bool
	Online, Unread   bool
	Playable         bool // false for an account entry without a series id
	When             string
	publish          time.Time
}

// hgMergedReservations lists this device's reservations and, signed in, the
// account's: unread releases first, then what is to come, the soonest
// first, then releases already opened.
func hgMergedReservations(h *hgApp) []hgReservation {
	var out []hgReservation
	at := map[string]int{}
	if h.res != nil {
		for _, e := range h.res.List() {
			at[strings.TrimPrefix(e.SeriesID, "reservation:")] = len(out)
			out = append(out, hgReservation{
				Series:      hg.Series{ID: e.SeriesID, Title: e.Title, CoverURL: e.CoverURL, EpisodeCount: e.EpisodeCount},
				SeasonLabel: e.SeasonLabel,
				InLocal:     true,
				Online:      e.Online(),
				Unread:      e.Online() && !e.SeenOnline,
				Playable:    !strings.HasPrefix(e.SeriesID, "reservation:"),
				When:        hgExpectedRelease(e),
				publish:     e.ExpectedPublishAt,
			})
		}
	}
	if h.auth.signedIn {
		for _, r := range slices.Concat(h.auth.resvUpcoming, h.auth.resvOnline) {
			key := strings.TrimPrefix(r.Series.ID, "reservation:")
			i, ok := at[key]
			if !ok {
				i = len(out)
				at[key] = i
				out = append(out, hgReservation{Series: r.Series})
			}
			it := &out[i]
			it.InCloud = true
			if r.Playable && !it.Playable {
				it.Series.ID, it.Playable = r.Series.ID, true
			}
			it.Series.Title = hgFirstNonEmpty(it.Series.Title, r.Series.Title)
			it.Series.CoverURL = hgFirstNonEmpty(it.Series.CoverURL, r.Series.CoverURL)
			it.Series.EpisodeCount = cmp.Or(it.Series.EpisodeCount, r.Series.EpisodeCount)
			it.Online = it.Online || r.Online
			if it.publish.IsZero() {
				it.publish = r.PublishAt
			}
			if !it.InLocal {
				it.When = hgFirstNonEmpty(r.PublishText, it.When)
				if it.When == "" && !r.PublishAt.IsZero() {
					it.When = r.PublishAt.Local().Format("1月2日上线")
				}
			}
		}
	}
	group := func(r hgReservation) int {
		switch {
		case r.Unread:
			return 0
		case !r.Online:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(out, func(x, y hgReservation) int {
		if c := cmp.Compare(group(x), group(y)); c != 0 || x.Online {
			return c
		}
		return cmp.Compare(hgPublishOrder(x.publish), hgPublishOrder(y.publish))
	})
	return out
}

func hgPublishOrder(t time.Time) int64 {
	if t.IsZero() {
		return math.MaxInt64
	}
	return t.Unix()
}

// hgSyncProgress reports the playing episode to the account: at once on a
// forced checkpoint (switch, pause, stop), otherwise every 30 s once the
// position moved 5 s. Reports never overlap; the newest waiting one is sent
// next.
func (a *app) hgSyncProgress(series hg.Series, ep hg.Episode, pos, dur time.Duration, force bool) {
	h := a.hg
	if h == nil || h.auth.api == nil || !h.auth.signedIn || series.ID == "" || ep.Index <= 0 {
		return
	}
	au := &h.auth
	now := time.Now()
	moved := au.upLastEp != ep.ID || (pos-au.upLastPos).Abs() >= hgCloudUploadMinDelta
	if !force && (now.Sub(au.upLastAt) < hgCloudUploadInterval || !moved) {
		return
	}
	if force && au.upLastEp == ep.ID && (pos-au.upLastPos).Abs() < time.Second {
		return
	}
	au.upLastAt, au.upLastPos, au.upLastEp = now, pos, ep.ID
	p := hg.CloudProgress{
		Series:       series,
		EpisodeID:    ep.ID,
		EpisodeIndex: ep.Index,
		Position:     pos,
		Duration:     dur,
		UpdatedAt:    now,
		EpisodeCount: series.EpisodeCount,
		BookType:     cmp.Or(au.histBy[series.ID].BookType, hg.BookTypeForContent(ep.ContentType), hg.BookTypeForContent(series.ContentType)),
	}
	if au.upBusy {
		au.upPending = &p
		return
	}
	a.hgSendProgress(p)
}

func (a *app) hgSendProgress(p hg.CloudProgress) {
	h := a.hg
	au, api, gen := &h.auth, h.auth.api, h.auth.gen
	ctx, cancel := context.WithTimeout(context.Background(), hgRequestTimeout)
	au.upBusy, au.upCancel = true, cancel
	go func() {
		err := api.UploadCloudProgress(ctx, p)
		cancel()
		a.post(func() {
			if a.hg != h || h.auth.gen != gen {
				return
			}
			au.upBusy, au.upCancel = false, nil
			if err == nil {
				if au.histBy == nil {
					au.histBy = map[string]hg.CloudProgress{}
				}
				au.histBy[p.Series.ID] = p
				au.hist = slices.DeleteFunc(au.hist, func(x hg.CloudProgress) bool { return x.Series.ID == p.Series.ID })
				au.hist = slices.Insert(au.hist, 0, p)
			}
			if next := au.upPending; next != nil {
				au.upPending = nil
				a.hgSendProgress(*next)
			}
		})
	}()
}

// hgSyncFavorite mirrors a 追剧 toggle on the account's shelf. The device's
// own favorite stays as the user set it whatever the account answers. A
// removal leaves the shelf at once and comes back if the account refuses.
func (a *app) hgSyncFavorite(series hg.Series, add bool) {
	h := a.hg
	if h == nil || h.auth.api == nil || !h.auth.signedIn || series.ID == "" {
		return
	}
	au, api, gen := &h.auth, h.auth.api, h.auth.gen
	before := au.favs
	if !add {
		au.favs = slices.DeleteFunc(slices.Clone(au.favs), func(f hg.CloudFavorite) bool { return f.Series.ID == series.ID })
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), hgRequestTimeout)
		favs, err := api.SetCloudFavorite(ctx, series.ID, add)
		cancel()
		a.post(func() {
			if a.hg != h || h.auth.gen != gen {
				return
			}
			if err != nil {
				a.toast = "红果账号追剧没同步上：" + err.Error()
				if !add {
					au.favs = before
				}
				return
			}
			au.favs, au.favLoaded, au.favErr = favs, true, ""
		})
	}()
}

// hgReserve asks the account to reserve an upcoming series, then rereads the
// upcoming list: only a listed reservation counts as done.
func (a *app) hgReserve(series hg.Series) {
	h := a.hg
	if h == nil || h.auth.api == nil || !h.auth.signedIn || series.ID == "" || h.auth.reserveBusy[series.ID] {
		return
	}
	au, api, gen := &h.auth, h.auth.api, h.auth.gen
	if au.reserveBusy == nil {
		au.reserveBusy = map[string]bool{}
	}
	au.reserveBusy[series.ID] = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), hgRequestTimeout)
		defer cancel()
		err := api.CloudReserve(ctx, series.ID)
		var upcoming []hg.CloudReservation
		var listErr error
		if err == nil {
			upcoming, listErr = api.CloudReservations(ctx, false)
		}
		a.post(func() {
			if a.hg != h || h.auth.gen != gen {
				return
			}
			delete(au.reserveBusy, series.ID)
			switch {
			case err != nil:
				a.toast = "预约失败：" + err.Error()
			case listErr != nil:
				a.toast = "红果已接受预约请求，尚未在账号列表确认"
			default:
				au.resvUpcoming, au.resvLoaded = upcoming, true
				a.toast = onOff(hgCloudReservedIn(au, series.ID), "已预约「"+series.Title+"」", "红果已接受预约请求，尚未在账号列表确认")
			}
		})
	}()
}

func hgCloudReservedIn(au *hgAuth, seriesID string) bool {
	return slices.ContainsFunc(au.resvUpcoming, func(r hg.CloudReservation) bool {
		return r.Series.ID == seriesID || r.Series.ID == "reservation:"+seriesID
	})
}

// hgStartQR fetches a fresh login code and polls it until it is confirmed,
// expires or the dialog closes.
func (a *app) hgStartQR() {
	h := a.hg
	api := a.hgAccount()
	if h == nil || api == nil {
		return
	}
	au := &h.auth
	a.hgStopQR()
	ctx, cancel := context.WithCancel(context.Background())
	au.qrCancel = cancel
	au.qrGen++
	gen := au.qrGen
	au.qrLoading, au.qrErr, au.qrBmp, au.qrStatus = true, "", nil, hg.QRWaiting
	au.qrMsg = "正在生成登录二维码…"
	live := func() bool { return a.hg == h && au.qrGen == gen && au.loginOpen }
	go func() {
		gctx, gcancel := context.WithTimeout(ctx, hgRequestTimeout)
		qr, err := api.QRGenerate(gctx)
		gcancel()
		bmp := decodeQRBitmap(qr.ImageBytes, err)
		a.post(func() {
			if !live() {
				if err == nil {
					api.QRCancel(qr.AttemptID)
				}
				return
			}
			au.qrLoading = false
			if err == nil && bmp == nil {
				err = errors.New("二维码图片无法显示，请刷新")
			}
			if err != nil {
				au.qrErr, au.qrMsg = err.Error(), ""
				return
			}
			au.qrID, au.qrBmp, au.qrMsg = qr.AttemptID, bmp, "请使用红果短剧 App 扫码登录"
		})
		if err != nil {
			return
		}
		tk := time.NewTicker(hgQRPollInterval)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				api.QRCancel(qr.AttemptID)
				return
			case <-tk.C:
			}
			pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
			res, perr := api.QRPoll(pctx, qr.AttemptID)
			pcancel()
			if ctx.Err() != nil {
				api.QRCancel(qr.AttemptID)
				return
			}
			if perr != nil && !errors.Is(perr, hg.ErrQRAttemptGone) {
				continue
			}
			refreshed := decodeQRBitmap(res.ImageBytes, nil)
			var acc hg.Account
			var cerr error
			if perr == nil && res.Status == hg.QRConfirmed {
				a.post(func() {
					if live() {
						au.qrStatus, au.qrMsg = hg.QRConfirmed, "正在校验账号数据…"
					}
				})
				cctx, ccancel := context.WithTimeout(ctx, hgRequestTimeout)
				acc, cerr = api.QRComplete(cctx, qr.AttemptID)
				ccancel()
			}
			a.post(func() {
				if !live() {
					return
				}
				a.hgApplyQRPoll(res, perr, refreshed, acc, cerr)
			})
			if perr != nil || res.Status == hg.QRExpired || res.Status == hg.QRCancelled || res.Status == hg.QRConfirmed {
				return
			}
		}
	}()
}

func decodeQRBitmap(img []byte, err error) *ui.Bitmap {
	if err != nil || len(img) == 0 {
		return nil
	}
	bmp, derr := ui.DecodeBitmap(img)
	if derr != nil {
		return nil
	}
	return bmp
}

func (a *app) hgApplyQRPoll(res hg.QRPollResult, perr error, refreshed *ui.Bitmap, acc hg.Account, cerr error) {
	au := &a.hg.auth
	if perr != nil {
		au.qrStatus, au.qrMsg = hg.QRExpired, "二维码已失效，请刷新二维码"
		return
	}
	au.qrStatus = res.Status
	switch res.Status {
	case hg.QRWaiting:
		au.qrMsg = "请使用红果短剧 App 扫码登录"
	case hg.QRScanned:
		au.qrMsg = "已扫码，请在手机确认"
	case hg.QRRefreshed:
		if refreshed != nil {
			au.qrBmp = refreshed
		}
		au.qrStatus, au.qrMsg = hg.QRWaiting, "二维码已更新，请重新扫码"
	case hg.QRExpired:
		au.qrMsg = "二维码已过期"
	case hg.QRCancelled:
		au.qrStatus, au.qrMsg = hg.QRExpired, "已在手机上取消，请刷新二维码"
	case hg.QRConfirmed:
		if cerr != nil {
			au.qrStatus, au.qrMsg, au.qrErr = hg.QRExpired, "", cerr.Error()
			return
		}
		a.hgOnLoginSuccess(acc)
	}
}

func (a *app) hgOnLoginSuccess(acc hg.Account) {
	h := a.hg
	api := h.auth.api
	h.auth = hgAuth{api: api, checked: true, gen: h.auth.gen + 1, signedIn: true, account: acc}
	a.toast = "已登录红果账号：" + hgFirstNonEmpty(acc.Name, "红果用户")
	a.hgRefreshCloud()
}

func (a *app) hgOpenLogin() {
	h := a.ensureHG()
	if a.hgAccount() == nil {
		a.toast = "红果账号不可用：" + hgFirstNonEmpty(h.err, "没有可写的配置目录")
		return
	}
	h.auth.accountOpen = false
	h.auth.loginOpen = true
	a.hgStartQR()
}

func (a *app) hgStopQR() {
	au := &a.hg.auth
	au.qrGen++
	if au.qrCancel != nil {
		au.qrCancel()
		au.qrCancel = nil
	}
	au.qrID = ""
	au.qrLoading = false
}

func (a *app) hgCloseLogin() {
	if a.hg == nil {
		return
	}
	a.hg.auth.loginOpen = false
	a.hgStopQR()
}

// hgCloseAuthDialogs closes the login or account dialog; it reports whether
// one was open.
func (a *app) hgCloseAuthDialogs() bool {
	if a.hg == nil {
		return false
	}
	switch {
	case a.hg.auth.loginOpen:
		a.hgCloseLogin()
	case a.hg.auth.accountOpen:
		a.hg.auth.accountOpen = false
	default:
		return false
	}
	return true
}

func (a *app) hgModalOpen() bool {
	return a.mode == modeHongguo && a.hg != nil && (a.hg.auth.loginOpen || a.hg.auth.accountOpen)
}
