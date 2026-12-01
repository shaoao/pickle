package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/bili"
)

const (
	biliMineTabHistory    = 0
	biliMineTabFavorites  = 1
	biliMineTabWatchLater = 2

	biliSearchTabVideo = 0
	biliSearchTabPGC   = 1
	biliSearchTabLive  = 2
	biliSearchTabUser  = 3
)

type biliDynamicState struct {
	items   []bili.Video
	seen    map[string]bool
	offset  string
	hasMore bool
	loaded  bool
	loading bool
	err     string
	gen     int
	vl      *biliVideoList // persistent list holder so ui.List keeps stable ListState pointer across frames
}

func (d *biliDynamicState) videoList() *biliVideoList {
	if d.vl == nil {
		d.vl = newBiliVideoList()
	}
	d.vl.items = d.items
	d.vl.hasMore = d.hasMore
	d.vl.loaded = d.loaded
	d.vl.loading = d.loading
	d.vl.err = d.err
	return d.vl
}

func (d *biliDynamicState) reset() {
	d.gen++
	d.items = nil
	d.seen = map[string]bool{}
	d.offset = ""
	d.hasMore = true
	d.loaded = false
	d.loading = false
	d.err = ""
	if d.vl != nil {
		d.vl.reset()
	}
}

type biliHistoryState struct {
	items   []bili.HistoryItem
	seen    map[string]bool
	cursor  bili.HistoryCursor
	hasMore bool
	loaded  bool
	loading bool
	err     string
	gen     int
	list    ui.ListState
}

func (h *biliHistoryState) reset() {
	h.gen++
	h.items = nil
	h.seen = map[string]bool{}
	h.cursor = bili.HistoryCursor{}
	h.hasMore = true
	h.loaded = false
	h.loading = false
	h.err = ""
	h.list = ui.ListState{}
}

type biliMineState struct {
	tab int // 0=history, 1=favorites, 2=watch later

	history *biliHistoryState

	folders        []bili.FavFolder
	foldersLoaded  bool
	foldersLoading bool
	foldersErr     string
	foldersGen     int
	activeFolderID int64
	favLists       map[int64]*biliVideoList

	watchLater        []bili.Video
	watchLaterLoaded  bool
	watchLaterLoading bool
	watchLaterErr     string
	watchLaterGen     int
	watchLaterList    ui.ListState
}

func newBiliMineState() *biliMineState {
	return &biliMineState{
		history:  &biliHistoryState{seen: map[string]bool{}, hasMore: true},
		favLists: map[int64]*biliVideoList{},
	}
}

func (m *biliMineState) favList(id int64) *biliVideoList {
	l := m.favLists[id]
	if l == nil {
		l = newBiliVideoList()
		m.favLists[id] = l
	}
	return l
}

func (m *biliMineState) resetAll() {
	m.history.reset()
	m.folders = nil
	m.foldersLoaded = false
	m.foldersLoading = false
	m.foldersErr = ""
	m.foldersGen++
	m.activeFolderID = 0
	m.favLists = map[int64]*biliVideoList{}
	m.watchLater = nil
	m.watchLaterLoaded = false
	m.watchLaterLoading = false
	m.watchLaterErr = ""
	m.watchLaterGen++
	m.watchLaterList = ui.ListState{}
}

type biliSpaceState struct {
	mid            int64
	fallbackName   string
	profile        bili.SpaceProfile
	profileLoaded  bool
	profileLoading bool
	profileErr     string
	profileGen     int
	followBusy     bool

	order         string // "pubdate", "click", "stow"
	videos        *biliVideoList
	guestFallback bool
}

// --- Dynamic Feed ---

func (a *app) biliLoadDynamic(reset bool) {
	b := a.bili
	if b == nil || b.svc == nil || !b.signedIn {
		return
	}
	if b.dynamic == nil {
		b.dynamic = &biliDynamicState{seen: map[string]bool{}, hasMore: true}
	}
	d := b.dynamic
	if reset {
		d.reset()
	}
	if d.loading || (!reset && d.loaded && !d.hasMore) {
		return
	}
	d.loading = true
	d.err = ""
	gen, offset, svc := d.gen, d.offset, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		pg, err := svc.DynamicVideos(ctx, offset)
		cancel()
		a.post(func() {
			if a.bili != b || d.gen != gen {
				return
			}
			d.loading = false
			if err != nil {
				d.err = err.Error()
				return
			}
			d.loaded = true
			d.err = ""
			if d.seen == nil {
				d.seen = map[string]bool{}
			}
			for _, v := range pg.Items {
				if v.BVID != "" {
					if d.seen[v.BVID] {
						continue
					}
					d.seen[v.BVID] = true
				}
				d.items = append(d.items, v)
			}
			d.offset = pg.NextOffset
			d.hasMore = pg.HasMore
		})
	}()
}

func (a *app) biliLoginRequiredCard(c *ui.Context, key, title, subtitle string) {
	ui.Column(c.Key("bili-need-login:"+key)).Grow(1).Center().Padding(32).Gap(12).Children(func() {
		if biliLogo != nil {
			ui.Image(c, biliLogo).Size(44, 44).Radius(12).Fit(ui.Cover)
		}
		ui.Text(c, title).FontSize(16).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, subtitle).FontSize(13).TextColor(pal.muted).TextAlign(ui.Center)
		if ui.Button(c.Key("bili-need-login-btn:"+key), "扫码登录 bilibili").Clicked() {
			a.biliOpenLogin()
		}
	})
}

func (a *app) biliDynamicView(c *ui.Context, b *biliApp) {
	if !b.signedIn {
		a.biliLoginRequiredCard(c, "dynamic", "登录查看关注 UP 主动态", "扫码登录后实时同步你关注的 UP 主最新视频更新")
		return
	}
	d := b.dynamic
	if d == nil {
		d = &biliDynamicState{seen: map[string]bool{}, hasMore: true}
		b.dynamic = d
	}
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("bili-dyn-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "关注动态").FontSize(17).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, "你关注的 UP 主最新视频投稿").FontSize(12.5).TextColor(pal.faint).Grow(1).SingleLine()
		rb := ui.ButtonBase(c.Key("bili-dyn-refresh")).Height(30).PaddingX(12).Gap(5).Radius(6).
			AlignItems(ui.Center).FocusRing(false).Cursor(ui.CursorPointer).Label("刷新动态")
		rb.Background(onOff(rb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
		rb.Children(func() {
			refreshIcon(c, rb, 13, pal.text)
			ui.Text(c, "刷新").FontSize(12.5).FontWeight(500).TextColor(pal.text).SingleLine()
		})
		if rb.Clicked() {
			a.biliLoadDynamic(true)
		}
	})

	vl := d.videoList()
	a.biliVideoGrid(c, b, "dynamic", vl, "暂无关注 UP 主的新视频", func() {
		a.biliLoadDynamic(false)
	}, func() {
		a.biliLoadDynamic(len(d.items) == 0)
	})
}

// --- Mine (History / Favorites / Watch Later) ---

func (a *app) biliEnsureMineLoaded() {
	b := a.bili
	if b == nil || !b.signedIn {
		return
	}
	if b.mine == nil {
		b.mine = newBiliMineState()
	}
	m := b.mine
	switch m.tab {
	case biliMineTabHistory:
		if !m.history.loaded && !m.history.loading && m.history.err == "" {
			a.biliLoadHistory(false)
		}
	case biliMineTabFavorites:
		if !m.foldersLoaded && !m.foldersLoading && m.foldersErr == "" {
			a.biliLoadMineFolders()
		} else if m.activeFolderID > 0 {
			fl := m.favList(m.activeFolderID)
			if !fl.loaded && !fl.loading && fl.err == "" {
				a.biliLoadFavFolderVideos(m.activeFolderID, false)
			}
		}
	case biliMineTabWatchLater:
		if !m.watchLaterLoaded && !m.watchLaterLoading && m.watchLaterErr == "" {
			a.biliLoadWatchLater()
		}
	}
}

func (a *app) biliLoadHistory(reset bool) {
	b := a.bili
	if b == nil || b.svc == nil || !b.signedIn {
		return
	}
	if b.mine == nil {
		b.mine = newBiliMineState()
	}
	h := b.mine.history
	if reset {
		h.reset()
	}
	if h.loading || (!reset && h.loaded && !h.hasMore) {
		return
	}
	h.loading = true
	h.err = ""
	gen, cur, svc := h.gen, h.cursor, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		pg, err := svc.History(ctx, cur)
		cancel()
		a.post(func() {
			if a.bili != b || h.gen != gen {
				return
			}
			h.loading = false
			if err != nil {
				h.err = err.Error()
				return
			}
			h.loaded = true
			h.err = ""
			if h.seen == nil {
				h.seen = map[string]bool{}
			}
			for _, it := range pg.Items {
				key := fmt.Sprintf("%s:%s:%d", it.Business, it.Video.BVID, it.EPID)
				if h.seen[key] {
					continue
				}
				h.seen[key] = true
				h.items = append(h.items, it)
			}
			h.cursor = pg.Next
			h.hasMore = pg.HasMore
		})
	}()
}

func (a *app) biliLoadMineFolders() {
	b := a.bili
	if b == nil || b.svc == nil || !b.signedIn {
		return
	}
	if b.mine == nil {
		b.mine = newBiliMineState()
	}
	m := b.mine
	if m.foldersLoading {
		return
	}
	m.foldersLoading = true
	m.foldersErr = ""
	m.foldersGen++
	gen, svc := m.foldersGen, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		folders, err := svc.FavFolders(ctx, 0)
		cancel()
		a.post(func() {
			if a.bili != b || m.foldersGen != gen {
				return
			}
			m.foldersLoading = false
			if err != nil {
				m.foldersErr = err.Error()
				return
			}
			m.foldersLoaded = true
			m.folders = folders
			if len(folders) > 0 {
				if m.activeFolderID == 0 {
					m.activeFolderID = folders[0].ID
				}
				a.biliLoadFavFolderVideos(m.activeFolderID, false)
			}
		})
	}()
}

func (a *app) biliLoadFavFolderVideos(folderID int64, reset bool) {
	b := a.bili
	if b == nil || b.svc == nil || !b.signedIn || folderID <= 0 {
		return
	}
	if b.mine == nil {
		b.mine = newBiliMineState()
	}
	l := b.mine.favList(folderID)
	if reset {
		l.reset()
	}
	if l.loading || (!reset && l.loaded && !l.hasMore) {
		return
	}
	l.loading = true
	l.err = ""
	gen, reqPage, svc := l.gen, max(1, l.page), b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		items, hasMore, err := svc.FavResources(ctx, folderID, reqPage)
		cancel()
		a.post(func() {
			if a.bili != b || l.gen != gen {
				return
			}
			l.loading = false
			if err != nil {
				l.err = err.Error()
				return
			}
			l.loaded = true
			l.err = ""
			l.appendUnique(items)
			l.page = reqPage + 1
			l.hasMore = hasMore
		})
	}()
}

func (a *app) biliLoadWatchLater() {
	b := a.bili
	if b == nil || b.svc == nil || !b.signedIn {
		return
	}
	if b.mine == nil {
		b.mine = newBiliMineState()
	}
	m := b.mine
	if m.watchLaterLoading {
		return
	}
	m.watchLaterLoading = true
	m.watchLaterErr = ""
	m.watchLaterGen++
	gen, svc := m.watchLaterGen, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		items, err := svc.WatchLater(ctx)
		cancel()
		a.post(func() {
			if a.bili != b || m.watchLaterGen != gen {
				return
			}
			m.watchLaterLoading = false
			if err != nil {
				m.watchLaterErr = err.Error()
				return
			}
			m.watchLaterLoaded = true
			m.watchLater = items
		})
	}()
}

func (a *app) biliAddWatchLater(bvid string) {
	if !a.biliRequireLogin("登录后可使用稍后再看") || bvid == "" {
		return
	}
	b := a.bili
	svc := b.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		err := svc.AddWatchLater(ctx, bvid)
		cancel()
		a.post(func() {
			if a.bili != b {
				return
			}
			if err != nil {
				a.toast = err.Error()
				return
			}
			if b.mine != nil {
				b.mine.watchLaterLoaded = false
			}
			a.toast = "已加入稍后再看"
		})
	}()
}

func (a *app) biliRemoveWatchLater(aid int64) {
	b := a.bili
	if b == nil || b.svc == nil || !b.signedIn || aid <= 0 {
		return
	}
	svc := b.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		err := svc.RemoveWatchLater(ctx, aid)
		cancel()
		a.post(func() {
			if a.bili != b {
				return
			}
			if err != nil {
				a.toast = err.Error()
				return
			}
			if b.mine != nil {
				filtered := b.mine.watchLater[:0]
				for _, v := range b.mine.watchLater {
					if v.AID != aid {
						filtered = append(filtered, v)
					}
				}
				b.mine.watchLater = filtered
			}
			a.toast = "已从稍后再看移除"
		})
	}()
}

func (a *app) biliMineView(c *ui.Context, b *biliApp) {
	if !b.signedIn {
		a.biliLoginRequiredCard(c, "mine", "登录同步我的 B 站空间", "扫码登录后可查看历史记录、收藏夹与稍后再看队列")
		return
	}
	if b.mine == nil {
		b.mine = newBiliMineState()
	}
	m := b.mine
	a.biliEnsureMineLoaded()

	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Column(c.Key("bili-mine-header")).Padding(8, inset+barGutter, 0, inset).Children(func() {
		ui.Row(c.Key("bili-mine-bar")).Height(42).Gap(24).AlignItems(ui.Center).Children(func() {
			if a.biliUnderlineTab(c, "bmine-hist", "历史记录", m.tab == biliMineTabHistory) {
				m.tab = biliMineTabHistory
				a.biliEnsureMineLoaded()
			}
			if a.biliUnderlineTab(c, "bmine-fav", "收藏夹", m.tab == biliMineTabFavorites) {
				m.tab = biliMineTabFavorites
				a.biliEnsureMineLoaded()
			}
			if a.biliUnderlineTab(c, "bmine-wl", "稍后再看", m.tab == biliMineTabWatchLater) {
				m.tab = biliMineTabWatchLater
				a.biliEnsureMineLoaded()
			}
			ui.Spacer(c)
			rb := ui.ButtonBase(c.Key("bili-mine-refresh")).Height(30).PaddingX(12).Gap(5).Radius(6).
				AlignItems(ui.Center).FocusRing(false).Cursor(ui.CursorPointer).Label("刷新")
			rb.Background(onOff(rb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
			rb.Children(func() {
				refreshIcon(c, rb, 13, pal.text)
				ui.Text(c, "刷新").FontSize(12.5).FontWeight(500).TextColor(pal.text).SingleLine()
			})
			if rb.Clicked() {
				switch m.tab {
				case biliMineTabHistory:
					a.biliLoadHistory(true)
				case biliMineTabFavorites:
					m.foldersLoaded = false
					if m.activeFolderID > 0 {
						a.biliLoadFavFolderVideos(m.activeFolderID, true)
					} else {
						a.biliLoadMineFolders()
					}
				case biliMineTabWatchLater:
					a.biliLoadWatchLater()
				}
			}
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
	})

	switch m.tab {
	case biliMineTabFavorites:
		a.biliMineFavoritesBody(c, b, m)
	case biliMineTabWatchLater:
		a.biliMineWatchLaterBody(c, b, m)
	default:
		a.biliMineHistoryBody(c, b, m.history)
	}
}

func (a *app) biliMineHistoryBody(c *ui.Context, b *biliApp, h *biliHistoryState) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	nItems := len(h.items)
	cols := biliWideCols(winW, inset)
	nRows := (nItems + cols - 1) / cols
	h.list.KeepOffset = true
	h.list.Key = func(row int) any {
		if row == nRows {
			return "bhist-foot"
		}
		it := h.items[row*cols]
		return fmt.Sprintf("%d:%s:%s:%d", cols, it.Business, it.Video.BVID, it.EPID)
	}
	ui.List(c.Key("bili-hist-list"), &h.list, nRows+1, func(row int) {
		if row >= nRows-2 && h.hasMore && !h.loading && h.err == "" {
			a.biliLoadHistory(false)
		}
		if row == nRows {
			ui.Column(c.Key("bhist-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				if h.err != "" {
					a.biliErrorBanner(c, "history", h.err, func() { a.biliLoadHistory(nItems == 0) })
					return
				}
				txt := ""
				switch {
				case h.loading:
					txt = "载入历史记录中…"
				case h.loaded && nItems == 0:
					txt = "暂无观看历史"
				case h.loaded && !h.hasMore:
					txt = "没有更多历史记录了"
				}
				if txt != "" {
					ui.Text(c, txt).FontSize(12.5).TextColor(pal.faint)
				}
			})
			return
		}
		biliWideRow(c, inset, cols, row, nItems, func(i int) { a.biliHistoryCard(c, b, i, h.items[i]) })
	}).Grow(1).Padding(8, 0, 0, 0)
}

// biliHistoryCard is a video of 观看历史: how far into it the user got, on
// its cover's foot and in words under the title, with when.
func (a *app) biliHistoryCard(c *ui.Context, b *biliApp, i int, it bili.HistoryItem) {
	v := it.Video
	progText := "尚未播放"
	switch {
	case it.Progress < 0:
		progText = "已看完"
	case it.Progress > 0:
		progText = "看到 " + biliClock(it.Progress)
	}
	if when := ago(it.ViewAt, time.Now()); when != "" {
		progText += " · " + when
	}
	if a.biliWideCardView(c, b, biliWideCard{
		key: fmt.Sprintf("bhist:%d:%s", i, v.BVID), title: v.Title, cover: v.Cover, dur: v.Duration,
		mark: func() {
			if v.Duration <= 0 || it.Progress == 0 {
				return
			}
			frac := float32(1)
			if it.Progress > 0 {
				frac = min(1, float32(it.Progress)/float32(v.Duration))
			}
			ui.Box(c).Absolute().Left(0).Right(0).Bottom(0).Height(4).Background(ui.RGBA(255, 255, 255, 0.25)).Children(func() {
				ui.Box(c).Absolute().Left(0).Top(0).Bottom(0).Width(248 * frac).Background(pal.accent)
			})
		},
		foot: func() {
			if it.Business == "pgc" {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					biliTag(c, biliFirstNonEmpty(v.Owner.Name, "番剧"), pal.accent, pal.accent.Alpha(0.16))
					if it.PartTitle != "" {
						ui.Text(c, it.PartTitle).FontSize(13.5).TextColor(pal.faint).SingleLine().Shrink(1).MinWidth(0)
					}
				})
			} else {
				biliUPLine(c, v.Owner.Name, it.PartTitle)
			}
			ui.Text(c, progText).FontSize(13.5).TextColor(onOff(it.Progress > 0, pal.accent.Alpha(0.85), pal.faint)).SingleLine()
		},
	}) {
		if it.Business == "pgc" && (it.SeasonID > 0 || it.EPID > 0) {
			a.biliOpenPGCAt(it.SeasonID, it.EPID, v.Title, v.Cover, max(0, it.Progress))
		} else {
			a.biliOpenVideoAt(v, max(0, it.Progress))
		}
	}
}

func (a *app) biliMineFavoritesBody(c *ui.Context, b *biliApp, m *biliMineState) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	if m.foldersErr != "" && len(m.folders) == 0 {
		ui.Column(c).Padding(16, inset).Children(func() {
			a.biliErrorBanner(c, "mine-fav-folders", m.foldersErr, a.biliLoadMineFolders)
		})
		return
	}
	if len(m.folders) > 0 {
		ui.ScrollHorizontal(c.Key("bili-fav-folders-bar")).Height(40+barGutter).Padding(8, inset+barGutter, barGutter, inset).Gap(8).AlignItems(ui.Center).Children(func() {
			for _, f := range m.folders {
				lbl := fmt.Sprintf("%s (%d)", f.Title, f.Count)
				if a.biliPill(c, fmt.Sprintf("bfavf:%d", f.ID), lbl, m.activeFolderID == f.ID) {
					m.activeFolderID = f.ID
					fl := m.favList(f.ID)
					if !fl.loaded && !fl.loading {
						a.biliLoadFavFolderVideos(f.ID, false)
					}
				}
			}
		})
	} else if m.foldersLoading {
		ui.Column(c).Grow(1).Center().Children(func() {
			ui.Text(c, "载入收藏夹列表中…").FontSize(12.5).TextColor(pal.faint)
		})
		return
	} else if m.foldersLoaded {
		ui.Column(c).Grow(1).Center().Children(func() {
			ui.Text(c, "暂无收藏夹").FontSize(12.5).TextColor(pal.faint)
		})
		return
	}

	if m.activeFolderID > 0 {
		fl := m.favList(m.activeFolderID)
		a.biliVideoGrid(c, b, fmt.Sprintf("fav:%d", m.activeFolderID), fl, "该收藏夹暂无视频", func() {
			a.biliLoadFavFolderVideos(m.activeFolderID, false)
		}, func() {
			a.biliLoadFavFolderVideos(m.activeFolderID, len(fl.items) == 0)
		})
	}
}

func (a *app) biliMineWatchLaterBody(c *ui.Context, b *biliApp, m *biliMineState) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	if m.watchLaterErr != "" && len(m.watchLater) == 0 {
		ui.Column(c).Padding(16, inset).Children(func() {
			a.biliErrorBanner(c, "watchlater", m.watchLaterErr, a.biliLoadWatchLater)
		})
		return
	}
	nItems := len(m.watchLater)
	cols := biliWideCols(winW, inset)
	nRows := (nItems + cols - 1) / cols
	m.watchLaterList.KeepOffset = true
	m.watchLaterList.Key = func(row int) any {
		if row == nRows {
			return "bwl-foot"
		}
		return fmt.Sprintf("%d:%s", cols, m.watchLater[row*cols].BVID)
	}
	ui.List(c.Key("bili-wl-list"), &m.watchLaterList, nRows+1, func(row int) {
		if row == nRows {
			ui.Column(c.Key("bwl-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				txt := ""
				switch {
				case m.watchLaterLoading:
					txt = "载入稍后再看中…"
				case m.watchLaterLoaded && nItems == 0:
					txt = "稍后再看列表为空"
				case m.watchLaterLoaded:
					txt = fmt.Sprintf("共 %d 个视频", nItems)
				}
				if txt != "" {
					ui.Text(c, txt).FontSize(12.5).TextColor(pal.faint)
				}
			})
			return
		}
		biliWideRow(c, inset, cols, row, nItems, func(i int) {
			v := m.watchLater[i]
			if a.biliWideCardView(c, b, biliWideCard{
				key: "bwl:" + v.BVID, title: v.Title, cover: v.Cover, dur: v.Duration,
				foot: func() {
					biliUPLine(c, v.Owner.Name, "")
					biliStatLine(c, v.Stat.View, v.Stat.Danmaku, v.Stat.Like)
				},
				aside: func() {
					if iconButton(c.Key(fmt.Sprintf("bwl-del:%d", v.AID)), iconClose, 14, pal.muted, "从稍后再看移除").AlignSelf(ui.Start).Clicked() {
						a.biliRemoveWatchLater(v.AID)
					}
				},
			}) {
				a.biliOpenVideo(v)
			}
		})
	}).Grow(1).Padding(8, 0, 0, 0)
}

// --- UP Space Page ---

func (a *app) biliOpenSpace(mid int64, name, avatar string) {
	if mid <= 0 {
		return
	}
	b := a.ensureBili()
	a.biliHidePlayer()
	a.biliStopLive()

	sp := &biliSpaceState{
		mid:          mid,
		fallbackName: strings.TrimSpace(name),
		profile: bili.SpaceProfile{
			MID:    mid,
			Name:   strings.TrimSpace(name),
			Avatar: avatar,
		},
		order:  "pubdate",
		videos: newBiliVideoList(),
	}
	p := &biliPage{
		kind:  biliPageSpace,
		title: biliFirstNonEmpty(name, fmt.Sprintf("UP 主 %d", mid)),
		space: sp,
	}
	b.stack = append(b.stack, p)
	a.biliLoadSpaceProfile(sp, p)
	a.biliLoadSpaceVideos(sp, false)
}

func (a *app) biliLoadSpaceProfile(sp *biliSpaceState, p *biliPage) {
	b := a.bili
	if b == nil || b.svc == nil || sp == nil {
		return
	}
	sp.profileLoading = true
	sp.profileErr = ""
	sp.profileGen++
	gen, mid, svc := sp.profileGen, sp.mid, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		prof, err := svc.SpaceProfile(ctx, mid)
		cancel()
		a.post(func() {
			if a.bili != b || sp.profileGen != gen {
				return
			}
			sp.profileLoading = false
			if err != nil {
				sp.profileErr = err.Error()
				return
			}
			sp.profileLoaded = true
			sp.profile = prof
			if prof.Name != "" {
				sp.fallbackName = prof.Name
				if p != nil {
					p.title = prof.Name
				}
			}
		})
	}()
}

func (a *app) biliLoadSpaceVideos(sp *biliSpaceState, reset bool) {
	b := a.bili
	if b == nil || b.svc == nil || sp == nil || sp.videos == nil {
		return
	}
	l := sp.videos
	if reset {
		l.reset()
		sp.guestFallback = false
	}
	if l.loading || (!reset && l.loaded && !l.hasMore) {
		return
	}
	l.loading = true
	l.err = ""
	gen, mid, reqPage, order, fallback, svc := l.gen, sp.mid, max(1, l.page), sp.order, sp.fallbackName, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		items, hasMore, guestFB, err := svc.SpaceVideos(ctx, mid, reqPage, order, fallback)
		cancel()
		a.post(func() {
			if a.bili != b || l.gen != gen {
				return
			}
			l.loading = false
			if err != nil {
				l.err = err.Error()
				return
			}
			l.loaded = true
			l.err = ""
			l.appendUnique(items)
			l.page = reqPage + 1
			l.hasMore = hasMore
			sp.guestFallback = guestFB
		})
	}()
}

func (a *app) biliToggleSpaceFollow(sp *biliSpaceState) {
	if !a.biliRequireLogin("请先扫码登录 B 站账号") || sp == nil || sp.followBusy {
		return
	}
	b := a.bili
	target := !sp.profile.IsFollowing
	sp.followBusy = true
	mid, svc := sp.mid, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		err := svc.FollowAuthor(ctx, mid, target)
		cancel()
		a.post(func() {
			if a.bili != b {
				return
			}
			sp.followBusy = false
			if err != nil {
				a.toast = err.Error()
				return
			}
			sp.profile.IsFollowing = target
			if target {
				sp.profile.Fans++
				a.toast = "已关注 " + sp.profile.Name
			} else {
				if sp.profile.Fans > 0 {
					sp.profile.Fans--
				}
				a.toast = "已取消关注"
			}
		})
	}()
}

func (a *app) biliSpaceView(c *ui.Context, b *biliApp, p *biliPage) {
	sp := p.space
	if sp == nil {
		return
	}
	prof := sp.profile

	winW, _ := c.Size()
	inset := biliPageInset(winW)

	// Authentic space.bilibili.com UP profile header card + underline sort tabs
	ui.Column(c.Key(fmt.Sprintf("bili-space-head:%d", sp.mid))).Padding(12, inset+barGutter, 0, inset).Gap(10).Children(func() {
		ui.Row(c).Padding(16, 20).Gap(16).Radius(10).AlignItems(ui.Center).
			Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
			a.biliAvatar(c, b, prof.Avatar, prof.Name, 64)
			ui.Column(c).Gap(5).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, biliFirstNonEmpty(prof.Name, fmt.Sprintf("UP %d", sp.mid))).FontSize(18).FontWeight(700).TextColor(pal.strong).SingleLine()
					if prof.Level > 0 {
						ui.Row(c).Height(18).PaddingX(6).Radius(4).AlignItems(ui.Center).Background(pal.pillBg).Children(func() {
							ui.Text(c, fmt.Sprintf("LV%d", prof.Level)).FontSize(10.5).FontWeight(700).TextColor(pal.text)
						})
					}
					if prof.VIPLabel != "" {
						ui.Row(c).Height(18).PaddingX(6).Radius(4).AlignItems(ui.Center).Background(pal.accent.Alpha(0.16)).Children(func() {
							ui.Text(c, prof.VIPLabel).FontSize(10.5).FontWeight(600).TextColor(pal.accent)
						})
					}
				})
				if prof.Sign != "" {
					ui.Text(c, prof.Sign).FontSize(12.5).TextColor(pal.muted).MaxLines(2)
				}
				ui.Row(c).Gap(18).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "粉丝 "+biliCount(prof.Fans)).FontSize(12.5).FontWeight(600).TextColor(pal.text)
					if prof.Likes > 0 {
						ui.Text(c, "获赞 "+biliCount(prof.Likes)).FontSize(12.5).TextColor(pal.muted)
					}
					if prof.ArchiveCount > 0 {
						ui.Text(c, fmt.Sprintf("投稿 %d", prof.ArchiveCount)).FontSize(12.5).TextColor(pal.muted)
					}
				})
			})
			label := "+ 关注"
			if prof.IsFollowing {
				label = "已关注"
			}
			fBtn := ui.ButtonBase(c.Key("bili-space-follow")).Height(34).PaddingX(18).Radius(6).
				Center().FocusRing(false).Disabled(sp.followBusy).Label(label)
			if prof.IsFollowing {
				fBtn.Background(onOff(fBtn.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.hairline)
			} else {
				fBtn.Background(onOff(fBtn.Hovered(), pal.accent.Alpha(0.88), pal.accent))
			}
			fBtn.Children(func() {
				ui.Text(c, label).FontSize(13).FontWeight(600).TextColor(onOff(prof.IsFollowing, pal.muted, white)).SingleLine()
			})
			if fBtn.Clicked() {
				a.biliToggleSpaceFollow(sp)
			}
		})

		ui.Column(c).Children(func() {
			ui.Row(c).Height(40).Gap(22).AlignItems(ui.Center).Children(func() {
				for _, ord := range []struct{ key, lbl string }{
					{"pubdate", "最新发布"},
					{"click", "最多播放"},
					{"stow", "最多收藏"},
				} {
					if a.biliUnderlineTab(c, "bsp-ord:"+ord.key, ord.lbl, sp.order == ord.key) && sp.order != ord.key {
						sp.order = ord.key
						a.biliLoadSpaceVideos(sp, true)
					}
				}
				if sp.guestFallback && !b.signedIn {
					ui.Spacer(c)
					ui.Text(c, "游客模式受风控限制，仅展示部分视频").FontSize(11.5).TextColor(pal.faint)
					if ui.Button(c.Key("bsp-login"), "登录看全部").Clicked() {
						a.biliOpenLogin()
					}
				}
			})
			ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
		})
	})

	a.biliVideoGrid(c, b, fmt.Sprintf("space:%d:%s", sp.mid, sp.order), sp.videos, "暂无投稿视频", func() {
		a.biliLoadSpaceVideos(sp, false)
	}, func() {
		a.biliLoadSpaceVideos(sp, len(sp.videos.items) == 0)
	})
}
