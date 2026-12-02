package app

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/bili"
	"douyin/internal/hg"
	"douyin/internal/rr"
	"douyin/internal/tvbox"
	"douyin/internal/yt"
)

// appMode selects which top-level product surface is active in the window.
type appMode uint8

// modeTikTok shows TikTok on MyDouyin's short-video surface: the same pages
// and player, with TikTok's state swapped in (swapVideoState).
const (
	modeDouyin appMode = iota
	modeHongguo
	modeTikTok
	modeBili
	modeYouTube
	modeRenren
	modeTVBox
)

func (m appMode) String() string {
	switch m {
	case modeHongguo:
		return "hongguo"
	case modeTikTok:
		return "tiktok"
	case modeBili:
		return "bilibili"
	case modeYouTube:
		return "youtube"
	case modeRenren:
		return "renren"
	case modeTVBox:
		return "tvbox"
	}
	return "douyin"
}

func parseAppMode(s string) appMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "hongguo":
		return modeHongguo
	case "tiktok":
		return modeTikTok
	case "bilibili", "bili":
		return modeBili
	case "youtube", "yt":
		return modeYouTube
	case "renren", "rrtv", "rrsp":
		return modeRenren
	case "tvbox", "tv", "mytv":
		return modeTVBox
	}
	return modeDouyin
}

// isShortVideo reports whether the shared Douyin/TikTok short-video surface
// owns the active window state.
func (a *app) isShortVideo() bool {
	return a.mode == modeDouyin || a.mode == modeTikTok
}

func (a *app) windowTitle() string {
	switch a.mode {
	case modeHongguo:
		return "Pickle · 红果"
	case modeTikTok:
		return "Pickle · TikTok"
	case modeBili:
		return "Pickle · B站"
	case modeYouTube:
		return "Pickle · YouTube"
	case modeRenren:
		return "Pickle · 人人"
	case modeTVBox:
		return "Pickle · TV"
	}
	return "Pickle"
}

func (a *app) brandLogo() *ui.Bitmap {
	switch a.mode {
	case modeHongguo:
		return hongguoLogo
	case modeTikTok:
		return tiktokLogo
	case modeBili:
		return biliLogo
	case modeYouTube:
		return youtubeLogo
	case modeRenren:
		return renrenLogo
	case modeTVBox:
		return tvboxLogo
	}
	return logo
}

// hgDir returns the persistent directory for Hongguo profile and history files,
// or "" when running without a settings file (such as in tests).
func (a *app) hgDir() string {
	if a.settingsFile == "" {
		return ""
	}
	return filepath.Dir(a.settingsFile)
}

func (a *app) hgConfig() hg.Config {
	return hg.Config{
		ProfileDir:  a.hgDir(),
		SignerURL:   strings.TrimSpace(a.hgSignerURL),
		SignerToken: strings.TrimSpace(a.hgSignerToken),
		Direct:      a.hgDirect,
	}
}

// ensureHG lazily creates the MyHongguo service and history store on first entry
// into MyHongguo mode. Staying in MyDouyin mode never calls this.
func (a *app) ensureHG() *hgApp {
	if a.hg != nil {
		return a.hg
	}
	cfg := a.hgConfig()
	h := newHGApp(cfg)
	newSvc := a.newHGService
	if newSvc == nil {
		newSvc = func(c hg.Config) (hg.Service, error) {
			return hg.New(c)
		}
	}
	svc, err := newSvc(cfg)
	if err != nil {
		h.err = err.Error()
	} else {
		h.svc = svc
		h.initImages(a)
	}
	histPath := ""
	if dir := a.hgDir(); dir != "" {
		histPath = filepath.Join(dir, "hongguo-history.json")
	}
	hist, herr := hg.NewHistoryStore(histPath)
	if herr != nil {
		if h.err == "" {
			h.err = herr.Error()
		}
		hist, _ = hg.NewHistoryStore("")
	}
	h.hist = hist
	resPath := ""
	if dir := a.hgDir(); dir != "" {
		resPath = filepath.Join(dir, hgReservationsFile)
	}
	res, rerr := hg.NewReservationStore(resPath)
	if rerr != nil {
		if h.err == "" {
			h.err = rerr.Error()
		}
		res, _ = hg.NewReservationStore("")
	}
	h.res = res
	for _, ch := range hgDiscoverChannels {
		a.loadHGDiscoverCache(h, ch)
	}
	a.hgPrefetchOrbitCovers(h)
	a.hgPrefetchDiscoverCovers(h, hgDiscoverChannels[0])
	a.hg = h
	return h
}

// reconfigureHG applies updated Hongguo settings when the service is already
// initialized, leaving pure Douyin sessions untouched.
func (a *app) reconfigureHG() {
	if a.hg == nil {
		return
	}
	cfg := a.hgConfig()
	if a.hg.svc != nil {
		if err := a.hg.svc.Reconfigure(cfg); err != nil {
			a.hg.err = err.Error()
			a.toast = "红果配置应用失败：" + err.Error()
			return
		}
		a.hg.cfg = cfg
		a.hg.err = ""
		a.hg.initImages(a)
		a.hgRetryIfErrored()
		return
	}
	newSvc := a.newHGService
	if newSvc == nil {
		newSvc = func(c hg.Config) (hg.Service, error) {
			return hg.New(c)
		}
	}
	svc, err := newSvc(cfg)
	if err != nil {
		a.hg.err = err.Error()
		a.toast = "红果配置应用失败：" + err.Error()
		return
	}
	a.hg.svc, a.hg.cfg, a.hg.err = svc, cfg, ""
	a.hg.initImages(a)
	a.hgRetryIfErrored()
}

// resetHGDevice resets the anonymous Hongguo device identity asynchronously.
func (a *app) resetHGDevice() {
	if a.hgResetBusy {
		return
	}
	h := a.ensureHG()
	if h.svc == nil {
		a.toast = "红果服务未就绪：" + h.err
		return
	}
	a.hgResetBusy = true
	svc := h.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := svc.ResetDevice(ctx)
		cancel()
		a.post(func() {
			a.hgResetBusy = false
			if err != nil {
				a.toast = "重置匿名设备失败：" + err.Error()
				return
			}
			a.toast = "已重置红果匿名设备"
			a.hgRetryIfErrored()
		})
	}()
}

// hgSuspend checkpoints active Hongguo episode progress and releases media
// playback when leaving MyHongguo mode, while keeping hgPagePlayer on the stack
// so returning to MyHongguo resumes at the saved position.
func (a *app) hgSuspend() {
	if a.hg != nil {
		a.hg.closeStackPrefetch()
		if a.hg.player != nil {
			hp := a.hg.player
			a.hgCheckpoint(true)
			hp.releasePlayer()
			hp.closePrefetch()
		}
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
}

// hgClose cleans up Hongguo resources on window close.
func (a *app) hgClose() {
	a.hgSuspend()
	if a.hg != nil && a.hg.hist != nil {
		_ = a.hg.hist.Flush()
	}
	a.hg = nil
}

func (a *app) biliDir() string {
	if a.settingsFile == "" {
		return ""
	}
	return filepath.Dir(a.settingsFile)
}

func (a *app) biliConfig() bili.Config {
	return bili.Config{
		ProfileDir: a.biliDir(),
		Direct:     true,
	}
}

// ensureBili lazily creates the MyBili state and pure-Go Bilibili client on
// first entry into MyBili mode.
func (a *app) ensureBili() *biliApp {
	if a.bili != nil {
		return a.bili
	}
	cfg := a.biliConfig()
	b := newBiliApp(cfg)
	newSvc := a.newBiliService
	if newSvc == nil {
		newSvc = func(c bili.Config) bili.Service {
			return bili.New(c)
		}
	}
	b.svc = newSvc(cfg)
	b.initImages(a)
	a.bili = b
	return b
}

// biliSuspend releases active Bilibili media playback when leaving MyBili mode,
// keeping the player page on the stack so returning resumes cleanly.
func (a *app) biliSuspend() {
	if a.bili != nil {
		a.biliCloseLogin()
		a.bili.accountOpen = false
		if a.bili.player != nil {
			bp := a.bili.player
			if bp.pl.vp != nil && !bp.finished {
				bp.resume = bp.currentPos()
				a.biliReportProgress(bp, bp.resume, true)
			}
			bp.releasePlayer()
		}
		if a.bili.live != nil {
			a.bili.live.closeAll()
		}
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
}

// biliClose cleans up Bilibili resources on window close.
func (a *app) biliClose() {
	a.biliSuspend()
	a.bili = nil
}

func (a *app) ytDir() string {
	if a.settingsFile == "" {
		return ""
	}
	return filepath.Dir(a.settingsFile)
}

func (a *app) ytConfig() yt.Config {
	return yt.Config{
		ProfileDir: a.ytDir(),
		ProxyURL:   strings.TrimSpace(a.proxyURL),
		AllowAV1:   ytSupportsAV1Hardware(),
		PreferH264: !ytSupportsAV1Hardware(),
		WebCookies: ytWebSignIn,
	}
}

// ensureYT lazily creates the MyYouTube state and pure-Go YouTube client on
// first entry into MyYouTube mode.
func (a *app) ensureYT() *ytApp {
	if a.yt != nil {
		return a.yt
	}
	cfg := a.ytConfig()
	y := newYTApp(cfg)
	newSvc := a.newYTService
	if newSvc == nil {
		newSvc = func(c yt.Config) yt.Service {
			return yt.New(c)
		}
	}
	y.svc = newSvc(cfg)
	a.ytWeb.a = a
	a.ytWeb.seedSigning(y.svc)
	y.initImages(a)
	a.yt = y
	return y
}

// ytSuspend releases active YouTube media playback when leaving MyYouTube mode,
// keeping the player page on the stack so returning resumes cleanly.
func (a *app) ytSuspend() {
	if a.yt != nil {
		a.yt.prefetch.close()
		a.ytCloseLogin()
		a.ytCloseVerify()
		a.yt.accountOpen = false
		a.ytCheckpoint()
		if a.yt.player != nil {
			yp := a.yt.player
			if yp.pl.vp != nil && !yp.finished {
				yp.resume = yp.at()
			}
			yp.releasePlayer()
		}
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
}

// ytClose cleans up YouTube resources on window close.
func (a *app) ytClose() {
	a.ytSuspend()
	a.yt = nil
}

func (a *app) rrDir() string {
	if a.settingsFile == "" {
		return ""
	}
	return filepath.Dir(a.settingsFile)
}

func (a *app) rrConfig() rr.Config {
	return rr.Config{
		ProfileDir:   a.rrDir(),
		Direct:       true,
		AllowHEVC:    false,
		PreferAliCDN: true,
	}
}

// ensureRR lazily creates the MyRenren state and pure-Go Renren Video client on
// first entry into MyRenren mode.
func (a *app) ensureRR() *rrApp {
	if a.rr != nil {
		return a.rr
	}
	cfg := a.rrConfig()
	r := newRRApp(cfg)
	newSvc := a.newRRService
	if newSvc == nil {
		newSvc = func(c rr.Config) rr.Service {
			return rr.New(c)
		}
	}
	r.svc = newSvc(cfg)
	r.initImages(a)
	a.rr = r
	return r
}

// rrSuspend checkpoints active Renren Video episode progress and releases media
// playback when leaving MyRenren mode, keeping the player page on the stack so
// returning resumes cleanly.
func (a *app) rrSuspend() {
	if a.rr != nil {
		a.rrCloseLogin()
		a.rr.accountOpen = false
		a.rrCheckpoint(true)
		if a.rr.player != nil {
			rp := a.rr.player
			if rp.pl.vp != nil && !rp.finished {
				rp.resume = rp.currentPos()
			}
			rp.releasePlayer()
		}
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
}

// rrClose cleans up Renren Video resources on window close.
func (a *app) rrClose() {
	a.rrSuspend()
	a.rr = nil
}

func (a *app) tvDir() string {
	if a.settingsFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(a.settingsFile), "tvbox")
}

func (a *app) tvConfig() tvbox.Config {
	return tvbox.Config{
		ProfileDir: a.tvDir(),
		ProxyURL:   strings.TrimSpace(a.proxyURL),
	}
}

// ensureTV lazily creates the MyTV state, pure-Go TVBox client and local
// subscription/history store on first entry into MyTV mode.
func (a *app) ensureTV() *tvApp {
	if a.tv != nil {
		return a.tv
	}
	cfg := a.tvConfig()
	newSvc := a.newTVService
	if newSvc == nil {
		newSvc = func(c tvbox.Config) tvbox.Service { return tvbox.New(c) }
	}
	t := newTVApp(cfg, newSvc(cfg), tvbox.NewStore(cfg.ProfileDir))
	t.initImages(a)
	a.tv = t
	return t
}

// tvSuspend checkpoints VOD progress and releases media playback when leaving
// MyTV mode, keeping the player page on the stack so returning resumes.
func (a *app) tvSuspend() {
	if a.tv != nil {
		a.tv.subDialogOpen = false
		a.tv.siteMenuOpen = false
		a.tvCheckpoint(true)
		if tp := a.tv.player; tp != nil {
			if tp.pl.vp != nil && !tp.finished {
				tp.resume = tp.currentPos()
			}
			tp.releasePlayer()
		}
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
}

// tvClose cleans up MyTV resources on window close.
func (a *app) tvClose() {
	a.tvSuspend()
	if a.tv != nil {
		if a.tv.compUICancel != nil {
			a.tv.compUICancel() // the dialog poller, which would outlive this MyTV
		}
		a.tv.releaseExtProxy()
		if a.tv.store != nil {
			_ = a.tv.store.Flush()
		}
		if cs := a.tv.companion(); cs != nil {
			_ = cs.Close() // reaps the local Java T3 engine
		}
	}
	a.tv = nil
}

// switchMode transitions cleanly between MyDouyin, MyHongguo, MyTikTok, MyBili,
// MyYouTube, and MyRenren, releasing active media from the outgoing mode and
// lazily initializing the target mode.
func (a *app) switchMode(next appMode) {
	a.brandMenuOpen = false
	if next == a.mode {
		return
	}
	if next == modeTikTok && a.ensureTikTokClient() == nil {
		return
	}
	a.sheet, a.notes, a.dms = nil, nil, nil
	a.sugSeq++
	a.ttWeb.layout = false
	a.shareOpen, a.moreOpen, a.qualityOpen, a.speedOpen, a.volumeOpen, a.dmSettingsOpen = false, false, false, false, false, false
	a.orbit.hotOpen = false
	a.group.open = false
	a.picViewer.open = false
	if a.liveChat != nil {
		a.liveChat.gifts.open = false
	}
	if a.theater || a.fullScreen() {
		a.setFullScreen(false)
	}

	switch {
	case a.isShortVideo():
		if len(a.pages) > 0 {
			a.cur().paused = a.paused
		}
		a.setPip(false)
		a.preload.close()
		a.closeLiveRoom()
		if a.held != nil {
			a.release(a.held)
		}
		for _, p := range a.pages {
			for _, s := range p.list {
				a.release(s)
			}
		}
		a.mainVideo.hide()
		a.mainVideo.player = nil
	case a.mode == modeHongguo:
		a.hgSuspend()
	case a.mode == modeBili:
		a.biliSuspend()
	case a.mode == modeYouTube:
		a.ytSuspend()
	case a.mode == modeRenren:
		a.rrSuspend()
	case a.mode == modeTVBox:
		a.tvSuspend()
	}

	if (a.mode == modeTikTok) != (next == modeTikTok) {
		a.swapVideoState(next == modeTikTok)
	}
	leftYouTube := a.mode == modeYouTube && next != modeYouTube
	a.mode = next
	if leftYouTube {
		a.ytWeb.touch() // shorten idle timeout after leaving YouTube
	}
	if a.win != nil {
		a.win.SetTitle(a.windowTitle())
	}
	switch next {
	case modeHongguo:
		a.ensureHG()
		a.hgEnsureActiveLoaded()
	case modeBili:
		a.ensureBili()
		a.biliEnsureActiveLoaded()
	case modeYouTube:
		a.ensureYT()
		a.ytEnsureActiveLoaded()
		a.ytPrewarm()
	case modeRenren:
		a.ensureRR()
		a.rrEnsureActiveLoaded()
	case modeTVBox:
		a.ensureTV()
		a.tvEnsureActiveLoaded()
	case modeTikTok:
		if a.win != nil && (!a.signedIn || a.me.ID == "") {
			a.startTikTokLogin()
		}
	default:
		a.startDouyinServices()
	}
	if a.isShortVideo() && len(a.pages) > 0 {
		a.paused = a.cur().paused
		a.fill()
	}
	a.saveSettings()
	a.redraw()
}

func brandBarLeftFor(goos string) float32 {
	if goos == "windows" {
		return 20
	}
	return contentLeft + 8
}

func brandBarLeft() float32 {
	return brandBarLeftFor(runtime.GOOS)
}

// windowButtonsInset is how far in from the left and right edges a strip
// along a player's top edge keeps, pad clear of the window's own buttons:
// macOS's traffic lights on the left, Windows' on the right. Only 网页全屏
// puts the player under them; full screen hides them, and TitleBar is zero.
func (a *app) windowButtonsInset(c *ui.Context, pad float32) (left, right float32) {
	if !a.theater {
		return pad, pad
	}
	bar := c.TitleBar()
	return bar.Left + pad, bar.Right + pad
}

func (a *app) brandMenuLeft() float32 {
	return brandBarLeft()
}

// brandSwitcher renders the unified top-left brand pill button that opens the
// mode-switching popover menu. Using ui.ButtonBase ensures clicks are handled
// instead of being swallowed by a parent DragWindow region.
func (a *app) brandSwitcher(c *ui.Context) {
	b := ui.ButtonBase(c.Key("brand-switcher")).Row().Height(34).Padding(0, 10, 0, 6).Gap(7).Radius(10).
		AlignItems(ui.Center).FocusRing(false).Label("切换模式")
	switch {
	case a.brandMenuOpen:
		b.Background(pal.press).Border(1, pal.hairline)
	case b.Hovered():
		b.Background(pal.hover)
	}
	b.Children(func() {
		ui.Image(c, a.brandLogo()).Size(22, 22)
		ui.Text(c, a.windowTitle()).FontSize(16).FontWeight(700).TextColor(pal.text).SingleLine()
		ui.Icon(c, iconChevronDown).Size(13, 13).TextColor(onOff(a.brandMenuOpen || b.Hovered(), pal.text, pal.muted))
	})
	if b.Clicked() {
		a.brandMenuOpen = !a.brandMenuOpen
	}
}

// brandMenu renders the floating glass mode-switcher popover and an outside
// click-catcher backdrop while a.brandMenuOpen is true.
func (a *app) brandMenu(c *ui.Context, x float32) {
	if !a.brandMenuOpen {
		return
	}
	ui.Box(c.Key("brand-menu-backdrop")).Absolute().Top(0).Left(0).Right(0).Bottom(0).ZIndex(70).
		HandleInput(func(ev ui.InputEvent) bool {
			if ev.Kind == ui.InputPointerDown {
				a.brandMenuOpen = false
				return true
			}
			return false
		})

	type modeItem struct {
		mode     appMode
		icon     *ui.Bitmap
		title    string
		subtitle string
		hint     string
	}
	items := []modeItem{
		{
			mode:     modeDouyin,
			icon:     logo,
			title:    "Pickle",
			subtitle: "刷抖音 · 直播 · 精选",
			hint:     onOff(runtime.GOOS == "darwin", "⌘1", "Ctrl+1"),
		},
		{
			mode:     modeHongguo,
			icon:     hongguoLogo,
			title:    "Pickle · 红果",
			subtitle: "免费短剧 · 漫剧 · 榜单",
			hint:     onOff(runtime.GOOS == "darwin", "⌘2", "Ctrl+2"),
		},
		{
			mode:     modeTikTok,
			icon:     tiktokLogo,
			title:    "Pickle · TikTok",
			subtitle: "For You · 字幕翻译 · 直播",
			hint:     onOff(runtime.GOOS == "darwin", "⌘3", "Ctrl+3"),
		},
		{
			mode:     modeBili,
			icon:     biliLogo,
			title:    "Pickle · B站",
			subtitle: "B站首页 · 热门 · 弹幕",
			hint:     onOff(runtime.GOOS == "darwin", "⌘4", "Ctrl+4"),
		},
		{
			mode:     modeYouTube,
			icon:     youtubeLogo,
			title:    "Pickle · YouTube",
			subtitle: "YouTube · 双语字幕 · 订阅",
			hint:     onOff(runtime.GOOS == "darwin", "⌘5", "Ctrl+5"),
		},
		{
			mode:     modeRenren,
			icon:     renrenLogo,
			title:    "Pickle · 人人",
			subtitle: "人人视频 · 美剧韩剧 · 弹幕",
			hint:     onOff(runtime.GOOS == "darwin", "⌘6", "Ctrl+6"),
		},
		{
			mode:     modeTVBox,
			icon:     tvboxLogo,
			title:    "Pickle · TV",
			subtitle: "TVBox 订阅 · T4 / CMS · 直播",
			hint:     onOff(runtime.GOOS == "darwin", "⌘7", "Ctrl+7"),
		},
	}

	ui.Column(c.Key("brand-menu")).Absolute().Top(50).Left(x).Width(272).Padding(6).Gap(4).Radius(14).
		Background(pal.popover).Border(1, pal.popoverBd).Shadow(0, 14, 34, -6, pal.cardShadow).ZIndex(75).Children(func() {
		for _, it := range items {
			active := a.mode == it.mode
			b := ui.ButtonBase(c.Key("mode:"+it.mode.String())).Row().Padding(9, 10).Gap(10).Radius(10).
				AlignItems(ui.Center).FocusRing(false).Label("切换到 " + it.title)
			switch {
			case b.Hovered():
				b.Background(pal.hover)
			case active:
				b.Background(pal.press)
			}
			b.Children(func() {
				ui.Image(c, it.icon).Size(28, 28)
				ui.Column(c).Gap(2).Grow(1).Shrink(1).MinWidth(0).Children(func() {
					ui.Text(c, it.title).FontSize(13.5).FontWeight(onOff(active, 700, 600)).
						TextColor(onOff(active, pal.strong, pal.text)).SingleLine()
					ui.Text(c, it.subtitle).FontSize(11.5).TextColor(pal.muted).SingleLine()
				})
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, it.hint).FontSize(11).TextColor(pal.faint).SingleLine()
					ui.Box(c).Size(14, 14).Center().Children(func() {
						if active {
							ui.Icon(c, iconCheck).Size(14, 14).TextColor(pal.accent)
						}
					})
				})
			})
			if b.Clicked() {
				a.switchMode(it.mode)
			}
		}
	})
}
