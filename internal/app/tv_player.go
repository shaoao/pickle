package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/hub"
	"douyin/internal/media"
	"douyin/internal/tvbox"
)

const (
	tvDrawerEpisodes   = 0
	tvDrawerDetail     = 1
	tvEpisodeGroupSize = 30
	tvEpisodeGroupMin  = 40 // fewer episodes show in one list
	tvSaveEvery        = 5 * time.Second
)

// tvPlayer is MyTV's active player: a VOD episode on one route, or a live
// channel on one of its lines. Both share the stage, controls and drawer.
type tvPlayer struct {
	live bool

	// VOD
	site          tvbox.Site
	vod           tvbox.Vod
	detail        tvbox.VodDetail
	detailLoading bool
	detailLoaded  bool
	detailErr     string
	detailGen     int
	routeIdx      int
	epIdx         int
	epGroup       int
	wantRoute     string
	wantEp        int
	favorite      bool

	// 片源: the same title on other sites or netdisks, from 同片归并.
	altSources  []tvbox.Vod
	altIdx      int
	triedRoutes map[int]bool
	triedAlts   map[int]bool

	// A video file in an OpenList / WebDAV library, played without a site.
	remoteLib   *tvbox.RemoteLibrary
	remoteEntry *tvbox.RemoteEntry

	// Live
	channel   tvbox.LiveChannel
	lineIdx   int
	lineTries int

	res       *tvbox.PlayResult
	streamIdx int

	pl       players
	loading  bool
	status   string
	cancel   context.CancelFunc
	loadGen  int
	errMsg   string
	qrApp    string // the app a spider's QR login asked for while resolving, "网盘" when it named none; it asks once
	paused   bool
	finished bool
	seeking  bool
	dragging bool
	resume   time.Duration
	lastAt   time.Duration
	seekTo   time.Duration
	seekWait seekWait
	dragAt   float32

	hud         hgStageHUD
	speedOpen   bool
	volumeOpen  bool
	streamOpen  bool
	subMenuOpen bool
	skipOpen    bool
	castOpen    bool

	// 片头片尾: the title's skip rule, and where a freshly opened stream
	// starts, settled once its duration is known (AVPlayer reports 0 at first).
	skip         tvbox.SkipRule
	introDone    bool // the intro was skipped once this episode
	startPending bool
	startAt      time.Duration

	cast *tvCast // the DLNA session, nil when not casting

	drawerOpen   bool
	drawerInit   bool
	drawerTab    int
	epList       ui.ListState
	detailScroll ui.ScrollState
	liveList     ui.ListState

	cues       []tvbox.SubtitleCue
	subIdx     int // -1 off
	subLoading bool
	subGen     int

	// 4K 海外源 and 在线字幕: the title's every.film IDs, looked up once and
	// shared by both. onlineSubs marks tracks from the open web, fetched
	// without the stream's request headers.
	meta             *tvbox.EveryfilmMeta
	movyLoading      bool
	movyGen          int
	movyNode         string // the pinned upstream server, "" = auto
	movyNodeUsed     string // the node serving the current 4K picture
	movy4K           bool   // the current picture is the Movy 4K stream
	movyNodeOpen     bool
	onlineSubLoading bool
	onlineSubs       map[string]bool

	hintDismissed bool
	lastSave      time.Time
}

func (tp *tvPlayer) route() (tvbox.PlayRoute, bool) {
	if tp == nil || tp.routeIdx < 0 || tp.routeIdx >= len(tp.detail.Routes) {
		return tvbox.PlayRoute{}, false
	}
	return tp.detail.Routes[tp.routeIdx], true
}

func (tp *tvPlayer) episodes() []tvbox.Episode {
	r, _ := tp.route()
	return r.Episodes
}

func (tp *tvPlayer) episode() (tvbox.Episode, bool) {
	eps := tp.episodes()
	if tp.epIdx < 0 || tp.epIdx >= len(eps) {
		return tvbox.Episode{}, false
	}
	return eps[tp.epIdx], true
}

// sourceLabel names where the VOD comes from: the site's protocol or the
// netdisk's kind.
func (tp *tvPlayer) sourceLabel() string {
	if tp.remoteLib != nil {
		return tvJoin(tp.site.Name, tp.remoteLib.Kind.Label())
	}
	return tvJoin(tp.site.Name, tp.site.Type.Label())
}

func (tp *tvPlayer) title() string {
	if tp.live {
		return tp.channel.Name
	}
	return tvFirst(tp.vod.Title, tp.detail.Vod.Title, tp.vod.ID)
}

func (tp *tvPlayer) year() string { return tvFirst(tp.vod.Year, tp.detail.Vod.Year) }

// series reports whether the VOD has episodes, so lookups ask for a TV show.
func (tp *tvPlayer) series() bool { return len(tp.episodes()) > 1 }

// seasonEpisode is the 1-based season and episode sent upstream; a movie is 1/1.
func (tp *tvPlayer) seasonEpisode() (int, int) {
	if tp.series() {
		return 1, tp.epIdx + 1
	}
	return 1, 1
}

// streamURL is the address playing (or to play): the chosen quality, the
// resolved URL, or the live line.
func (tp *tvPlayer) streamURL() string {
	if tp.live {
		if tp.lineIdx >= 0 && tp.lineIdx < len(tp.channel.URLs) {
			return tp.channel.URLs[tp.lineIdx]
		}
		return ""
	}
	if tp.res == nil {
		return ""
	}
	if tp.streamIdx >= 0 && tp.streamIdx < len(tp.res.Streams) && tp.res.Streams[tp.streamIdx].URL != "" {
		return tp.res.Streams[tp.streamIdx].URL
	}
	return tp.res.URL
}

func (tp *tvPlayer) headers() map[string]string {
	if tp.live {
		return tp.channel.Headers
	}
	if tp.res == nil {
		return nil
	}
	return tp.res.Headers
}

func (tp *tvPlayer) stageKey() string {
	if tp.live {
		return fmt.Sprintf("live:%s:%d", tp.channel.Name, tp.lineIdx)
	}
	return fmt.Sprintf("%s:%s:%d:%d", tp.site.Key, tp.vod.ID, tp.routeIdx, tp.epIdx)
}

func (tp *tvPlayer) releasePlayer() {
	if tp == nil {
		return
	}
	if tp.cancel != nil {
		tp.cancel()
		tp.cancel = nil
	}
	tp.loading = false
	tp.loadGen++
	tp.pl.close()
	tp.pl = players{}
	tp.seeking = false
}

func (tp *tvPlayer) isSeeking() bool {
	if tp.pl.live != nil {
		return tp.pl.live.Seeking()
	}
	if cp, ok := tp.pl.vp.(hgClockPlayer); ok {
		return cp.Seeking()
	}
	return false
}

func (tp *tvPlayer) at() time.Duration {
	switch {
	case tp.pl.live != nil:
		if p, ok := tp.pl.vp.(*streamPlayer); ok {
			p.update()
		}
		return tp.pl.live.Position()
	case tp.pl.vp != nil:
		if cp, ok := tp.pl.vp.(hgClockPlayer); ok {
			return cp.Position()
		}
	}
	return tp.resume
}

func (tp *tvPlayer) currentPos() time.Duration {
	if tp.seeking && tp.isSeeking() {
		return tp.seekTo
	}
	return tp.at()
}

func (tp *tvPlayer) duration() time.Duration {
	if tp.live || tp.pl.vp == nil {
		return 0
	}
	if tp.pl.live != nil {
		if d := tp.pl.live.Duration(); d > 0 {
			return d
		}
	}
	if sp, ok := tp.pl.vp.(*streamPlayer); ok && sp.engine != nil && sp.engine.Duration() > 0 {
		return sp.engine.Duration()
	}
	if cp, ok := tp.pl.vp.(hgClockPlayer); ok {
		return cp.Duration()
	}
	return 0
}

func (tp *tvPlayer) ended(at, dur time.Duration) bool {
	if tp.live || tp.pl.vp == nil || tp.paused || tp.finished || (tp.seeking && tp.isSeeking()) {
		return false
	}
	if errors.Is(tp.pl.vp.Err(), io.EOF) {
		return true
	}
	if sp, ok := tp.pl.vp.(*streamPlayer); ok && sp.engine != nil && sp.engine.Ended() {
		return true
	}
	return dur > 2*time.Second && at >= dur-300*time.Millisecond
}

func (tp *tvPlayer) applyVolume(gain float64, muted bool) {
	if tp.pl.live != nil {
		tp.pl.live.SetLoudnessNorm(loudnessNormNow.Load())
		tp.pl.live.SetMuted(muted)
		tp.pl.live.SetVolume(gain)
	}
	if cp, ok := tp.pl.vp.(hgClockPlayer); ok {
		cp.SetMuted(muted)
		cp.SetVolume(gain)
	}
}

func (tp *tvPlayer) applySpeed(speed float64) {
	if tp.live || speed <= 0 {
		return
	}
	if tp.pl.live != nil {
		tp.pl.live.SetSpeed(speed)
	}
	if cp, ok := tp.pl.vp.(hgClockPlayer); ok {
		cp.SetSpeed(speed)
	}
}

func (tp *tvPlayer) playMedia(gain float64, muted bool) {
	if tp.pl.vp == nil {
		return
	}
	tp.pl.vp.Play()
	tp.applyVolume(gain, muted)
	if tp.pl.live != nil {
		tp.pl.live.Play()
	}
}

func (tp *tvPlayer) pauseMedia() {
	if tp.pl.vp == nil {
		return
	}
	tp.pl.vp.Pause()
	if tp.pl.live != nil {
		tp.pl.live.Pause()
	}
}

func (tp *tvPlayer) seekMedia(t time.Duration) {
	if tp.pl.live != nil {
		tp.pl.live.Seek(t)
	}
	if cp, ok := tp.pl.vp.(hgClockPlayer); ok {
		cp.Seek(t)
	}
	tp.seekTo, tp.seeking = t, true
	tp.lastAt, tp.resume = t, t
	tp.finished = false
}

// --- App-level lifecycle & controls ---

func (a *app) tvPlaying() bool {
	if a.mode != modeTVBox || a.tv == nil {
		return false
	}
	top := a.tv.top()
	return top != nil && top.kind == tvPagePlayer
}

func (a *app) tvLivePlaying() bool {
	if a.mode != modeTVBox || a.tv == nil {
		return false
	}
	top := a.tv.top()
	return top != nil && top.kind == tvPageLive
}

func (a *app) tvApplyVolume(gain float64, muted bool) {
	if a.tv != nil && a.tv.player != nil {
		a.tv.player.applyVolume(gain, muted)
	}
}

func (a *app) tvApplySpeed(speed float64) {
	if a.tv != nil && a.tv.player != nil {
		a.tv.player.applySpeed(speed)
	}
}

func (a *app) tvStopPlayer() {
	if a.tv != nil && a.tv.player != nil {
		a.tvCheckpoint(true)
		tp := a.tv.player
		a.tvCastStop(tp)
		tp.releasePlayer()
		tp.detailGen++
		tp.subGen++
		a.tv.player = nil
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
	if a.theater || a.fullScreen() {
		a.setFullScreen(false)
	}
}

// tvEnsurePlayerResumed reopens the stream at its saved position when
// returning to MyTV after tvSuspend released it.
func (a *app) tvEnsurePlayerResumed() {
	t := a.tv
	if t == nil || t.player == nil {
		return
	}
	tp := t.player
	if tp.pl.vp != nil || tp.loading || tp.detailLoading || tp.errMsg != "" || tp.finished {
		return
	}
	switch {
	case tp.live || tp.res != nil:
		a.tvOpenStream(tp, tp.resume)
	case !tp.detailLoaded:
		a.tvLoadDetail(tp)
	default: // suspended while the address was resolving
		a.tvPlayEpisode(tp.routeIdx, max(0, tp.epIdx), tp.resume)
	}
}

func (a *app) tvPlayerEscape() bool {
	if a.tv == nil || a.tv.player == nil {
		return false
	}
	tp := a.tv.player
	if tp.menuOpen() {
		a.tvCloseMenus(tp)
		return true
	}
	return false
}

// tvCheckpoint saves the VOD episode and position to MyTV's history and the
// cross-mode timeline, at most every tvSaveEvery unless forced.
func (a *app) tvCheckpoint(force bool) {
	t := a.tv
	if t == nil || t.player == nil || t.player.live {
		return
	}
	tp := t.player
	ep, ok := tp.episode()
	if !ok || tp.vod.ID == "" {
		return
	}
	pos := tp.currentPos()
	if pos <= 0 {
		return
	}
	now := time.Now()
	if !force && !tp.lastSave.IsZero() && now.Sub(tp.lastSave) < tvSaveEvery {
		return
	}
	tp.lastSave = now
	route, _ := tp.route()
	dur := tp.duration()
	if t.store != nil {
		_ = t.store.SaveHistory(tvbox.HistoryEntry{
			SiteKey:     tp.site.Key,
			SiteName:    tp.site.Name,
			VodID:       tp.vod.ID,
			Title:       tp.title(),
			CoverURL:    tp.vod.CoverURL,
			RouteFlag:   route.Flag,
			EpisodeIdx:  tp.epIdx,
			EpisodeName: ep.Name,
			Position:    pos,
			Duration:    dur,
			UpdatedAt:   now,
		})
	}
	a.recordItem(hub.Item{
		Source:   hub.TVBox,
		ID:       tvHubEncodeID(tp.site.Key, tp.vod.ID),
		Episode:  tp.epIdx + 1,
		Title:    tp.title(),
		Author:   tvJoin(tp.site.Name, ep.Name),
		Cover:    tp.vod.CoverURL,
		Duration: dur,
		Progress: pos,
	})
}

func (a *app) tvTogglePlay() {
	if a.tv == nil || a.tv.player == nil {
		return
	}
	tp := a.tv.player
	if tp.pl.vp == nil {
		return
	}
	if tp.finished {
		tp.finished = false
		tp.seekMedia(0)
		tp.seekWait.start()
		tp.paused = false
		tp.playMedia(a.loudness(), a.muted)
		return
	}
	tp.paused = !tp.paused
	if tp.paused {
		a.tvCheckpoint(true)
		tp.pauseMedia()
	} else {
		volumeNow.Store(a.loudness())
		tp.playMedia(a.loudness(), a.muted)
	}
}

func (a *app) tvSeek(tp *tvPlayer, target time.Duration) {
	if tp == nil || tp.live || tp.pl.vp == nil {
		return
	}
	if dur := tp.duration(); dur > time.Second {
		target = min(target, dur-time.Second)
	}
	tp.seekMedia(max(0, target))
	tp.seekWait.start()
}

func (a *app) tvSeekRelative(d time.Duration) {
	if a.tv != nil && a.tv.player != nil {
		tp := a.tv.player
		a.tvSeek(tp, tp.currentPos()+d)
	}
}

func (a *app) tvStepEpisode(delta int) {
	if a.tv == nil || a.tv.player == nil || a.tv.player.live {
		return
	}
	tp := a.tv.player
	next := tp.epIdx + delta
	if next >= 0 && next < len(tp.episodes()) {
		a.tvPlayEpisode(tp.routeIdx, next, 0)
	}
}

// --- Opening a VOD ---

// tvOpenVod opens v, resuming its saved episode and position if any.
func (a *app) tvOpenVod(v tvbox.Vod) {
	t := a.ensureTV()
	epIdx, route, pos := -1, "", time.Duration(0)
	if t.store != nil {
		if h, ok := t.store.LookupHistory(v.SiteKey, v.ID); ok {
			epIdx, route, pos = h.EpisodeIdx, h.RouteFlag, h.Position
		}
	}
	a.tvOpenVodAt(v.SiteKey, v, epIdx, route, pos)
}

// tvOpenVodAt opens v on siteKey at episode epIdx of route (or the first
// route) from progress, waiting for the subscription when it is not loaded.
func (a *app) tvOpenVodAt(siteKey string, v tvbox.Vod, epIdx int, route string, progress time.Duration) {
	t := a.ensureTV()
	if v.Folder && v.ID != "" {
		// Posted: the click comes from inside the poster list, whose state
		// opening the folder resets.
		a.post(func() { a.tvOpenFolder(siteKey, v) })
		return
	}
	if v.ID == "" || v.ID == "msearchdetail" || v.ID == "no_data" {
		// Recommendation walls (e.g. 豆瓣 / 片单) emit items with empty vod_id;
		// clicking them jumps to global search across playable sites.
		if title := strings.TrimSpace(v.Title); title != "" {
			a.tvSearch(title)
		}
		return
	}
	if libID, ok := strings.CutPrefix(siteKey, tvRemotePrefix); ok {
		lib, ok := t.libraryByID(libID)
		if !ok {
			a.toast = "网盘「" + tvFirst(v.SiteName, libID) + "」已被移除"
			return
		}
		a.tvOpenRemoteAt(lib, tvbox.RemoteEntry{LibraryID: lib.ID, LibraryName: lib.Name, Path: v.ID, Name: path.Base(v.ID), CoverURL: v.CoverURL}, progress)
		return
	}
	if t.loaded == nil {
		if len(t.state.Subscriptions) == 0 && t.activeSub.URL == "" {
			a.toast = "请先添加 TVBox 订阅"
			return
		}
		t.pendingOpen = &tvOpenReq{siteKey: siteKey, vod: v, epIdx: epIdx, route: route, progress: progress}
		a.tvEnsureActiveLoaded()
		return
	}
	site, ok := t.site(siteKey)
	if !ok {
		a.toast = "当前订阅中没有站点「" + tvFirst(v.SiteName, siteKey) + "」"
		return
	}
	if v.Action != "" || tvIsConfigCenterSite(site) {
		a.tvRunSpiderAction(site, v)
		return
	}
	v.SiteKey = site.Key
	v.SiteName = tvFirst(v.SiteName, site.Name)
	tp := &tvPlayer{
		site:      site,
		vod:       v,
		epIdx:     -1,
		wantRoute: route,
		wantEp:    epIdx,
		resume:    max(0, progress),
		subIdx:    -1,
	}
	if t.store != nil {
		tp.favorite = t.store.IsFavorite(site.Key, v.ID)
	}
	a.tvPushPlayer(&tvPage{kind: tvPagePlayer, title: tp.title()}, tp)
	a.tvLoadDetail(tp)
}

// tvOpenMergedVod opens one title found on several sources: the one watched
// before, else the fastest probed site, else the first; the others become
// the player's 片源.
func (a *app) tvOpenMergedVod(m tvbox.MergedVod) {
	t := a.ensureTV()
	if len(m.Hits) == 0 {
		return
	}
	pick := -1
	if t.store != nil {
		for i, v := range m.Hits {
			if _, ok := t.store.LookupHistory(v.SiteKey, v.ID); ok {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		pick = max(0, t.fastestProbe(m.Hits))
	}
	prev := t.player
	a.tvOpenVod(m.Hits[pick])
	if tp := t.player; tp != nil && tp != prev && len(m.Hits) > 1 {
		tp.altSources, tp.altIdx = m.Hits, pick
	}
}

// tvSwitchAltSource plays the same title from another 片源, at the same
// episode and position.
func (a *app) tvSwitchAltSource(tp *tvPlayer, idx int) {
	t := a.tv
	if t == nil || tp == nil || idx < 0 || idx >= len(tp.altSources) || idx == tp.altIdx {
		return
	}
	alts, v := tp.altSources, tp.altSources[idx]
	ep, pos := max(0, tp.epIdx), tp.currentPos()
	if tp.epIdx < 0 {
		ep, pos = max(0, tp.wantEp), tp.resume
	}
	a.tvOpenVodAt(v.SiteKey, v, ep, "", pos)
	if nt := t.player; nt != nil && nt != tp {
		nt.altSources, nt.altIdx = alts, idx
		nt.drawerOpen, nt.drawerInit, nt.drawerTab = tp.drawerOpen, true, tvDrawerEpisodes
	}
}

// tvFallbackVOD tries another untried direct route on the same site, then
// another untried 片源 from altSources (up to 4 auto-switches).
func (a *app) tvFallbackVOD(tp *tvPlayer) bool {
	if tp == nil || tp.remoteLib != nil {
		return false
	}
	if tp.triedRoutes == nil {
		tp.triedRoutes = map[int]bool{}
	}
	tp.triedRoutes[tp.routeIdx] = true
	for i, r := range tp.detail.Routes {
		if tp.triedRoutes[i] || len(r.Episodes) == 0 || !tvbox.IsDirectMediaURL(r.Episodes[0].URL) {
			continue
		}
		ep := tp.epIdx
		if ep < 0 || ep >= len(r.Episodes) {
			ep = 0
		}
		a.tvPlayEpisode(i, ep, tp.resume)
		tp.status = fmt.Sprintf("当前线路不可用，正在切换 %s…", tvFirst(r.Flag, fmt.Sprintf("线路 %d", i+1)))
		return true
	}
	if len(tp.altSources) <= 1 {
		return false
	}
	tried := tp.triedAlts
	if tried == nil {
		tried = map[int]bool{}
	}
	tried[tp.altIdx] = true
	if len(tried) >= 4 {
		return false
	}
	for off := 1; off < len(tp.altSources); off++ {
		next := (tp.altIdx + off) % len(tp.altSources)
		if tried[next] {
			continue
		}
		name := tvFirst(tp.altSources[next].SiteName, tp.altSources[next].SiteKey)
		a.tvSwitchAltSource(tp, next)
		if nt := a.tv.player; nt != nil && nt != tp {
			nt.triedAlts = tried
			nt.status = fmt.Sprintf("当前片源不可用，正在切换 %s…", name)
		}
		return true
	}
	return false
}

// tvOpenRemoteFile plays a video file of a netdisk library, resuming where
// it was left.
func (a *app) tvOpenRemoteFile(lib tvbox.RemoteLibrary, e tvbox.RemoteEntry) {
	t := a.ensureTV()
	var pos time.Duration
	if t.store != nil {
		if h, ok := t.store.LookupHistory(tvRemotePrefix+lib.ID, e.Path); ok {
			pos = h.Position
		}
	}
	a.tvOpenRemoteAt(lib, e, pos)
}

// tvOpenRemoteAt shows a netdisk file as a one-episode VOD, so history,
// favorites, subtitles and handoff work as for a site's.
func (a *app) tvOpenRemoteAt(lib tvbox.RemoteLibrary, e tvbox.RemoteEntry, resume time.Duration) {
	t := a.ensureTV()
	if t.cine() == nil {
		a.toast = "当前客户端不支持网盘播放"
		return
	}
	v := tvRemoteVod(lib, e)
	v.Remarks = ""
	name := tvFirst(e.Name, path.Base(e.Path))
	tp := &tvPlayer{
		site:         tvbox.Site{Key: v.SiteKey, Name: lib.Name},
		vod:          v,
		remoteLib:    &lib,
		remoteEntry:  &e,
		detailLoaded: true,
		detail: tvbox.VodDetail{Vod: v, Routes: []tvbox.PlayRoute{{
			Flag:     lib.Kind.Label(),
			Episodes: []tvbox.Episode{{Name: name, URL: e.Path}},
		}}},
		epIdx:  -1,
		subIdx: -1,
	}
	if t.store != nil {
		tp.favorite = t.store.IsFavorite(v.SiteKey, v.ID)
	}
	a.tvPushPlayer(&tvPage{kind: tvPagePlayer, title: v.Title}, tp)
	a.tvPlayEpisode(0, 0, resume)
}

// tvPushPlayer shows tp on page pg, replacing a player already on top.
func (a *app) tvPushPlayer(pg *tvPage, tp *tvPlayer) {
	t := a.tv
	t.siteMenuOpen = false
	if top := t.top(); top != nil && top.kind != tvPageSearch {
		if t.player != nil {
			a.tvCheckpoint(true)
			a.tvCastStop(t.player)
			t.player.releasePlayer()
			t.player.detailGen++
			t.player.subGen++
		}
		a.mainVideo.hide()
		a.mainVideo.player = nil
		t.stack[len(t.stack)-1] = pg
	} else {
		a.tvStopPlayer()
		t.stack = append(t.stack, pg)
	}
	t.player = tp
}

func (a *app) tvLoadDetail(tp *tvPlayer) {
	t := a.tv
	if t == nil || t.svc == nil {
		return
	}
	tp.detailGen++
	gen := tp.detailGen
	tp.detailLoading, tp.detailErr = true, ""
	svc, site, id := t.svc, tp.site, tp.vod.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), tvRequestTimeout)
		d, err := svc.Detail(ctx, site, id)
		cancel()
		a.post(func() {
			if a.tv != t || t.player != tp || tp.detailGen != gen {
				return
			}
			tp.detailLoading = false
			if err == nil && d == nil {
				err = tvbox.ErrNoPlayableURL
			}
			if err != nil {
				tp.detailErr = tvErrorText(err)
				return
			}
			tp.detailLoaded = true
			tp.detail = *d
			tp.vod = tvMergeVod(tp.vod, d.Vod)
			routeIdx := tvbox.PickDefaultRoute(d.Routes, tp.wantRoute)
			if len(d.Routes) == 0 || len(d.Routes[routeIdx].Episodes) == 0 {
				tp.detailErr = "这部影片没有可播放的剧集"
				return
			}
			epIdx, resume := tp.wantEp, tp.resume
			if epIdx < 0 || epIdx >= len(d.Routes[routeIdx].Episodes) {
				epIdx, resume = 0, 0
			}
			a.tvPlayEpisode(routeIdx, epIdx, resume)
		})
	}()
}

// tvMergeVod keeps what the list knew where the detail leaves it out.
func tvMergeVod(base, d tvbox.Vod) tvbox.Vod {
	out := d
	out.SiteKey, out.SiteName = base.SiteKey, tvFirst(d.SiteName, base.SiteName)
	out.ID = tvFirst(d.ID, base.ID)
	out.Title = tvFirst(d.Title, base.Title)
	out.CoverURL = tvFirst(d.CoverURL, base.CoverURL)
	out.Remarks = tvFirst(d.Remarks, base.Remarks)
	out.Year = tvFirst(d.Year, base.Year)
	out.Area = tvFirst(d.Area, base.Area)
	out.TypeName = tvFirst(d.TypeName, base.TypeName)
	return out
}

// tvPlayEpisode plays episode epIdx of route routeIdx from resume. Watching
// in 4K carries over to the new episode; when that episode has no 4K stream
// it falls back to the site.
func (a *app) tvPlayEpisode(routeIdx, epIdx int, resume time.Duration) {
	t := a.tv
	if t == nil || t.player == nil {
		return
	}
	tp := t.player
	a.tvPlayEpisodeCore(tp, routeIdx, epIdx, resume, tp.movy4K || tp.movyLoading)
}

// tvPlayEpisodeCore resets for the episode and resolves it — in 4K when the
// caller keeps the overseas mode, from the site otherwise.
func (a *app) tvPlayEpisodeCore(tp *tvPlayer, routeIdx, epIdx int, resume time.Duration, keepMovy bool) {
	t := a.tv
	if t == nil || t.player != tp {
		return
	}
	if routeIdx < 0 || routeIdx >= len(tp.detail.Routes) || epIdx < 0 || epIdx >= len(tp.detail.Routes[routeIdx].Episodes) {
		return
	}
	if tp.pl.vp != nil && !tp.finished {
		a.tvCheckpoint(true)
	}
	tp.releasePlayer()
	tp.routeIdx, tp.epIdx = routeIdx, epIdx
	tp.epGroup = epIdx / tvEpisodeGroupSize
	tp.wantRoute, tp.wantEp = tp.detail.Routes[routeIdx].Flag, epIdx
	tp.res, tp.streamIdx = nil, 0
	tp.cues, tp.subIdx, tp.subLoading = nil, -1, false
	tp.subGen++
	tp.errMsg, tp.finished, tp.paused, tp.dragging = "", false, false, false
	tp.hintDismissed = false
	tp.resume, tp.lastAt, tp.lastSave = max(0, resume), 0, time.Time{}
	tp.introDone, tp.startPending = false, false
	tp.movy4K, tp.movyLoading = false, false
	tp.movyGen++
	if t.store != nil {
		tp.skip = t.store.GetSkipRule(tp.site.Key, tp.vod.ID)
	}
	if c := tp.cast; c != nil { // the renderer follows to this episode once it opens
		c.releaseProxy()
		tp.cast = &tvCast{dev: c.dev, gen: c.gen + 1}
	}
	if keepMovy {
		a.tvFetchMovy4K(tp, true)
		return
	}
	a.tvResolve(tp)
}

// tvResolve asks the site for the episode's playable address, then opens it.
func (a *app) tvResolve(tp *tvPlayer) {
	t := a.tv
	ep, ok := tp.episode()
	if t == nil || t.svc == nil || !ok {
		return
	}
	route, _ := tp.route()
	if tp.cancel != nil {
		tp.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	tp.cancel = cancel
	tp.loadGen++
	gen := tp.loadGen
	tp.loading, tp.status, tp.errMsg = true, "正在解析播放地址…", ""
	svc, site, cine, lib := t.svc, tp.site, t.cine(), tp.remoteLib
	if site.Type == tvbox.SiteSpider {
		a.tvStartCompanionUI()
	}
	go func() {
		reqTimeout := tvRequestTimeout
		if site.Type == tvbox.SiteSpider {
			reqTimeout = 45 * time.Second
		}
		rctx, rcancel := context.WithTimeout(ctx, reqTimeout)
		var res *tvbox.PlayResult
		var err error
		if lib != nil && cine != nil {
			var r *tvbox.RemotePlayResult
			if r, err = cine.PlayRemote(rctx, *lib, ep.URL); r != nil {
				res = &tvbox.PlayResult{URL: r.URL, Headers: r.Headers, Subs: r.Subs, NeedExternalHint: r.NeedExternalHint}
			}
		} else {
			res, err = svc.Play(rctx, site, route.Flag, ep.URL)
		}
		rcancel()
		a.post(func() {
			if a.tv != t || t.player != tp || tp.loadGen != gen || ctx.Err() != nil {
				return
			}
			tp.loading, tp.cancel, tp.status = false, nil, ""
			cancel()
			if err == nil && res == nil {
				err = tvbox.ErrNoPlayableURL
			}
			if err != nil {
				tp.errMsg = tvErrorText(err)
				return
			}
			tp.res = res
			if res.Message != "" {
				a.toast = res.Message
			}
			if len(res.Subs) > 0 {
				a.tvLoadSubtitle(tp, tvPickSubtitle(res.Subs))
			}
			if tp.streamURL() == "" {
				tp.errMsg = tvErrorText(onOff(res.Parse || res.JX, tvbox.ErrNeedWebSniff, tvbox.ErrNoPlayableURL))
				return
			}
			if res.Parse && !tvbox.IsDirectMediaURL(tp.streamURL()) {
				for i, r := range tp.detail.Routes {
					if i != tp.routeIdx && len(r.Episodes) > 0 && tvbox.IsDirectMediaURL(r.Episodes[0].URL) {
						ep := tp.epIdx
						if ep >= len(r.Episodes) {
							ep = 0
						}
						a.tvPlayEpisode(i, ep, tp.resume)
						return
					}
				}
				tp.errMsg = tvErrorText(tvbox.ErrNeedWebSniff)
				return
			}
			a.tvOpenStream(tp, tp.resume)
		})
	}()
}

// tvOpenStream opens tp's current stream address in the built-in player.
func (a *app) tvOpenStream(tp *tvPlayer, resume time.Duration) {
	t := a.tv
	if t == nil || t.svc == nil {
		return
	}
	url := tp.streamURL()
	if url == "" {
		tp.errMsg = tvErrorText(tvbox.ErrNoPlayableURL)
		return
	}
	tp.releasePlayer()
	ctx, cancel := context.WithCancel(context.Background())
	tp.cancel = cancel
	gen := tp.loadGen
	tp.loading, tp.errMsg = true, ""
	tp.status = onOff(tp.live, "正在连接直播源…", "正在打开视频流…")
	openFn := a.openTVStream
	if openFn == nil {
		openFn = openStreamPlayers
	}
	native := a.win != nil && media.NativeAvailable
	opts := media.StreamOptions{Headers: tp.headers(), Client: t.svc.MediaClient(), FilterAds: !tp.live && t.state.AdsFiltered()}
	vod := !tp.live
	go func() {
		pl, err := openFn(ctx, url, opts, native, vod)
		a.post(func() { a.tvFinishStream(tp, gen, ctx, cancel, pl, resume, err) })
	}()
}

func (a *app) tvFinishStream(tp *tvPlayer, gen int, ctx context.Context, cancel context.CancelFunc, pl players, resume time.Duration, err error) {
	t := a.tv
	if t == nil || t.player != tp || tp.loadGen != gen || ctx.Err() != nil {
		pl.close()
		cancel()
		return
	}
	tp.loading, tp.cancel, tp.status = false, nil, ""
	cancel()
	if err != nil {
		pl.close()
		if tp.live && tp.lineTries+1 < len(tp.channel.URLs) {
			tp.lineTries++
			tp.lineIdx = (tp.lineIdx + 1) % len(tp.channel.URLs)
			a.tvOpenStream(tp, 0)
			tp.status = fmt.Sprintf("线路 %d 不可用，正在切换线路 %d…", (tp.lineIdx+len(tp.channel.URLs)-1)%len(tp.channel.URLs)+1, tp.lineIdx+1)
			return
		}
		if !tp.live && a.tvFallbackVOD(tp) {
			return
		}
		tp.errMsg = "播放失败：" + tvErrorText(err)
		return
	}
	tp.pl = pl
	tp.errMsg, tp.finished, tp.lineTries = "", false, 0
	tp.applySpeed(a.playSpeed())
	tp.lastAt, tp.resume = 0, 0
	tp.startAt, tp.startPending = max(0, resume), !tp.live
	if !a.tvApplyStart(tp, tp.duration()) && resume > 0 && !tp.live {
		tp.seekMedia(resume) // checked again once the duration is known
	}
	volumeNow.Store(a.loudness())
	if c := tp.cast; c != nil {
		tp.paused = true // the renderer plays it
		if !c.pending && c.src != tp.streamURL() {
			a.tvCastTo(tp, c.dev)
		}
		return
	}
	tp.paused = false
	tp.playMedia(a.loudness(), a.muted)
}

// tvApplyStart settles where a freshly opened VOD stream starts once dur is
// known: the saved position (again, if the player dropped the early seek),
// else past the intro, else from the top. It reports whether it ran.
func (a *app) tvApplyStart(tp *tvPlayer, dur time.Duration) bool {
	if !tp.startPending || dur <= 0 {
		return false
	}
	tp.startPending = false
	resume := tp.startAt
	if resume >= dur-time.Second { // finished last time: start over
		resume = 0
	}
	intro := tvSec(tp.skip.IntroSec)
	at := tp.at()
	if resume == 0 && tp.startAt > 0 {
		at = 0 // the early seek's position no longer counts
	}
	switch {
	case resume > 0:
		if at+3*time.Second < resume {
			tp.seekMedia(resume)
		}
	case intro > 0 && !tp.introDone && tp.cast == nil && dur > intro+15*time.Second && at < intro:
		tp.introDone = true
		a.tvSeek(tp, intro)
		a.toast = "已跳过片头 " + tvClock(intro)
	case tp.startAt > 0: // the early seek went to a finished position
		a.tvSeek(tp, 0)
	}
	return true
}

// tvSelectStream switches to another quality of the resolved episode,
// keeping the position.
func (a *app) tvSelectStream(tp *tvPlayer, idx int) {
	if tp == nil || tp.res == nil || idx < 0 || idx >= len(tp.res.Streams) || idx == tp.streamIdx {
		return
	}
	pos := tp.currentPos()
	tp.streamIdx = idx
	a.tvOpenStream(tp, pos)
}

// tvSwitchMovy4K plays the episode from the Movy 4K overseas upstream,
// looking up the title's TMDB / IMDb IDs first. The current picture keeps
// playing until a stream is found.
func (a *app) tvSwitchMovy4K(tp *tvPlayer) {
	a.tvFetchMovy4K(tp, false)
}

// tvFetchMovy4K is the switch's fetch core, shared with episode changes in
// 4K mode: those fall back to the site's stream when the episode is missing
// overseas instead of leaving a dead picture.
func (a *app) tvFetchMovy4K(tp *tvPlayer, episodeFallback bool) {
	t := a.tv
	if t == nil || tp == nil || tp.live || tp.movyLoading {
		return
	}
	extra := t.extra()
	if extra == nil {
		a.toast = "当前客户端不支持 4K 海外源"
		return
	}
	tp.movyLoading = true
	tp.movyGen++
	gen := tp.movyGen
	title, year, series, key, meta := tp.title(), tp.year(), tp.series(), tp.stageKey(), tp.meta
	node := tp.movyNode
	season, ep := tp.seasonEpisode()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*tvRequestTimeout)
		defer cancel()
		if meta == nil {
			if m, err := extra.LookupEveryfilm(ctx, title, year, series); err == nil {
				meta = m
			}
		}
		var tmdbID int
		var imdbID string
		if meta != nil {
			tmdbID, _ = strconv.Atoi(meta.TMDBID)
			imdbID = meta.IMDbID
		}
		res, err := extra.FetchMovy4K(ctx, tmdbID, imdbID, title, year, series, node, season, ep)
		a.post(func() {
			if a.tv != t || t.player != tp {
				return
			}
			if tp.meta == nil {
				tp.meta = meta
			}
			if tp.movyGen != gen || tp.stageKey() != key {
				return
			}
			tp.movyLoading = false
			if err != nil {
				if episodeFallback {
					a.toast = "本集没有 4K 海外源，已切回站内源"
					a.tvResolve(tp)
					return
				}
				a.toast = "4K 海外源匹配失败：" + tvErrorText(err)
				return
			}
			if !a.tvPlayMovy(tp, res) {
				if episodeFallback {
					a.toast = "本集没有 4K 海外源，已切回站内源"
					a.tvResolve(tp)
					return
				}
				a.toast = "没有找到「" + title + "」的 4K 海外源"
			}
		})
	}()
}

// tvBackToSiteSource leaves the 4K stream for the site's one, picking the
// picture up where it was.
func (a *app) tvBackToSiteSource(tp *tvPlayer) {
	if tp == nil || !tp.movy4K || tp.movyLoading {
		return
	}
	pos := tp.currentPos()
	a.tvPlayEpisodeCore(tp, tp.routeIdx, tp.epIdx, pos, false)
	a.toast = "已切回站内源"
}

// tvPlayMovy opens res in place of the site's stream at the same position,
// with its qualities in 画质 and its subtitles in 字幕. It reports false when
// res has nothing playable.
func (a *app) tvPlayMovy(tp *tvPlayer, res *tvbox.MovyResult) bool {
	if res == nil {
		return false
	}
	var streams []tvbox.PlayStream
	var first tvbox.MovyStream
	for _, s := range res.Streams {
		if s.URL == "" {
			continue
		}
		if len(streams) == 0 {
			first = s
		}
		label := s.Quality
		if label == "" && s.Height > 0 {
			label = fmt.Sprintf("%dp", s.Height)
		}
		streams = append(streams, tvbox.PlayStream{Label: label, URL: s.URL})
	}
	if len(streams) == 0 {
		return false
	}
	pos := tp.currentPos()
	if tp.cancel != nil { // a resolve still in flight would replace this stream
		tp.cancel()
	}
	tp.loadGen++
	tp.res = &tvbox.PlayResult{URL: first.URL, Streams: streams, Headers: first.Headers, Subs: res.Subs}
	tp.streamIdx = 0
	tp.movy4K = true
	tp.movyNodeUsed = tvFirst(res.Provider, first.Provider)
	a.tvLoadSubtitle(tp, onOff(len(res.Subs) > 0, tvPickSubtitle(res.Subs), -1))
	a.tvOpenStream(tp, pos)
	a.toast = "已切换 4K 海外源（" + tvJoin(tvFirst(res.Provider, first.Provider), tvFirst(streams[0].Label, "原画")) + "）"
	return true
}

// tvSearchOnlineSubs looks up subtitles for the episode on the open web and
// adds the new ones to the 字幕 menu.
func (a *app) tvSearchOnlineSubs(tp *tvPlayer) {
	t := a.tv
	if t == nil || tp == nil || tp.live || tp.onlineSubLoading {
		return
	}
	extra := t.extra()
	if extra == nil {
		a.toast = "当前客户端不支持在线字幕"
		return
	}
	q := tvbox.OnlineSubQuery{Title: tp.title(), Year: tp.year(), IsTV: tp.series()}
	if q.IsTV {
		q.Season, q.Episode = tp.seasonEpisode()
	}
	if m := tp.meta; m != nil {
		q.TMDBID, q.IMDbID = m.TMDBID, m.IMDbID
	}
	tp.onlineSubLoading = true
	key := tp.stageKey()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), tvRequestTimeout)
		subs, err := extra.SearchOnlineSubtitles(ctx, q)
		cancel()
		a.post(func() {
			if a.tv != t || t.player != tp {
				return
			}
			tp.onlineSubLoading = false
			if tp.stageKey() != key {
				return
			}
			if err != nil {
				a.toast = "在线字幕搜索失败：" + tvErrorText(err)
				return
			}
			if tp.res == nil {
				tp.res = &tvbox.PlayResult{}
			}
			if tp.onlineSubs == nil {
				tp.onlineSubs = make(map[string]bool)
			}
			seen := make(map[string]bool, len(tp.res.Subs))
			for _, s := range tp.res.Subs {
				seen[s.URL] = true
			}
			added := 0
			for _, s := range subs {
				if s.URL == "" || seen[s.URL] {
					continue
				}
				seen[s.URL], tp.onlineSubs[s.URL] = true, true
				tp.res.Subs = append(tp.res.Subs, s)
				added++
			}
			a.toast = onOff(added > 0, fmt.Sprintf("找到 %d 条在线字幕，在字幕菜单里选择", added), "没有找到新的在线字幕")
		})
	}()
}

func (a *app) tvRetry(tp *tvPlayer) {
	switch {
	case tp.live:
		tp.lineTries = 0
		a.tvOpenStream(tp, 0)
	case !tp.detailLoaded:
		a.tvLoadDetail(tp)
	default:
		a.tvPlayEpisode(tp.routeIdx, max(0, tp.epIdx), tp.resume)
	}
}

func (a *app) tvToggleFavorite(tp *tvPlayer) {
	t := a.tv
	if t == nil || t.store == nil || tp == nil || tp.live {
		return
	}
	on, err := t.store.ToggleFavorite(tvbox.FavoriteEntry{
		SiteKey:  tp.site.Key,
		SiteName: tp.site.Name,
		VodID:    tp.vod.ID,
		Title:    tp.title(),
		CoverURL: tp.vod.CoverURL,
		Remarks:  tp.vod.Remarks,
		AddedAt:  time.Now(),
	})
	if err != nil {
		a.toast = "收藏失败：" + err.Error()
		return
	}
	tp.favorite = on
	a.toast = onOff(on, "已加入收藏", "已取消收藏")
}

// --- Live ---

// tvOpenLive plays ch from its first line, on a 直播 page over the current one.
func (a *app) tvOpenLive(ch tvbox.LiveChannel) {
	a.ensureTV()
	if len(ch.URLs) == 0 {
		a.toast = "这个频道没有可用线路"
		return
	}
	tp := &tvPlayer{live: true, channel: ch, subIdx: -1}
	a.tvPushPlayer(&tvPage{kind: tvPageLive, title: ch.Name}, tp)
	a.tvOpenStream(tp, 0)
}

func (a *app) tvSelectLine(tp *tvPlayer, idx int) {
	if tp == nil || !tp.live || idx < 0 || idx >= len(tp.channel.URLs) || idx == tp.lineIdx {
		return
	}
	tp.lineIdx, tp.lineTries = idx, 0
	a.tvOpenStream(tp, 0)
}

// --- Subtitles ---

// tvPickSubtitle prefers a Chinese track, else the first.
func tvPickSubtitle(subs []tvbox.SubtitleTrack) int {
	for i, s := range subs {
		l := strings.ToLower(s.Lang + " " + s.Name)
		for _, k := range []string{"zh", "chi", "chs", "cht", "中", "简", "繁"} {
			if strings.Contains(l, k) {
				return i
			}
		}
	}
	return 0
}

func (a *app) tvLoadSubtitle(tp *tvPlayer, idx int) {
	t := a.tv
	tp.subGen++
	tp.cues, tp.subLoading = nil, false
	if t == nil || t.svc == nil || tp.res == nil || idx < 0 || idx >= len(tp.res.Subs) {
		tp.subIdx = -1
		return
	}
	tp.subIdx, tp.subLoading = idx, true
	gen, svc, track, hdrs := tp.subGen, t.svc, tp.res.Subs[idx], tp.res.Headers
	if tp.onlineSubs[track.URL] { // the stream's cookies and tokens stay with its host
		hdrs = nil
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), tvRequestTimeout)
		cues, err := svc.FetchSubtitle(ctx, track, hdrs)
		cancel()
		a.post(func() {
			if a.tv != t || tp.subGen != gen {
				return
			}
			tp.subLoading = false
			if err != nil {
				a.toast = "字幕加载失败：" + err.Error()
				return
			}
			tp.cues = cues
		})
	}()
}

func tvSubtitleLabel(s tvbox.SubtitleTrack, idx int) string {
	return tvFirst(s.Name, s.Lang, fmt.Sprintf("字幕 %d", idx+1))
}

// --- External player handoff ---

func (a *app) tvHandoffLabel() string {
	if a.tv != nil {
		if p, ok := a.tv.tvExternalPlayer(); ok {
			return "用 " + p.Name + " 打开"
		}
	}
	return "外部播放"
}

// tvHandoff opens tp's stream in the chosen external player, through the
// loopback proxy when the stream needs headers, and pauses the built-in one.
// Without a player it copies the address.
func (a *app) tvHandoff(tp *tvPlayer) {
	t := a.tv
	if t == nil || tp == nil {
		return
	}
	src := tp.streamURL()
	if src == "" {
		a.toast = "还没有可交给外部播放器的地址"
		return
	}
	player, ok := t.tvExternalPlayer()
	if !ok {
		_ = copyText(src)
		a.toast = "没有找到 IINA / mpv / PotPlayer / VLC，已复制播放地址"
		return
	}
	if tp.pl.vp != nil && !tp.paused {
		tp.paused = true
		a.tvCheckpoint(true)
		tp.pauseMedia()
	}
	headers := tp.headers()
	title := tp.title()
	if ep, ok := tp.episode(); ok && !tp.live {
		title = tvJoin(title, ep.Name)
	}
	vod := !tp.live
	filterAds := vod && t.state.AdsFiltered()
	var client = t.svc.MediaClient()
	launch := a.launchExternalPlayer
	if launch == nil {
		launch = tvbox.LaunchExternalPlayer
	}
	t.releaseExtProxy()
	a.toast = "正在交给 " + player.Name + "…"
	go func() {
		target, release := src, func() {}
		if len(headers) > 0 && (strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://")) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			u, rel, err := media.ExposeProxy(ctx, src, media.StreamOptions{Headers: headers, Client: client, FilterAds: filterAds}, vod)
			cancel()
			if err == nil {
				target, release, headers = u, rel, nil
			}
		}
		err := launch(player, target, title, headers)
		a.post(func() {
			if err != nil {
				release()
				a.toast = "外部播放器启动失败：" + err.Error()
				return
			}
			if a.tv != t {
				release()
				return
			}
			t.releaseExtProxy()
			t.extProxyRelease = release
			a.toast = "已用 " + player.Name + " 打开"
		})
	}()
}

// --- Tick ---

func (a *app) tvTick(tp *tvPlayer, at, dur time.Duration) {
	t := a.tv
	if t == nil || tp.pl.vp == nil {
		return
	}
	if tp.seeking {
		if tp.isSeeking() {
			return
		}
		tp.seeking = false
		tp.lastAt = at
		return
	}
	if tp.live || a.tvApplyStart(tp, dur) {
		return
	}
	if tp.paused || tp.finished {
		return
	}
	outro := tvSec(tp.skip.OutroSec)
	skipOutro := outro > 0 && dur > outro+30*time.Second && at >= dur-outro && tp.epIdx+1 < len(tp.episodes())
	if skipOutro || tp.ended(at, dur) {
		tp.finished = true
		a.tvCheckpoint(true)
		if next := tp.epIdx + 1; next < len(tp.episodes()) {
			if skipOutro {
				a.toast = "已跳过片尾，播放下一集"
			}
			a.post(func() {
				if a.tv == t && t.player == tp && tp.epIdx+1 == next {
					a.tvPlayEpisode(tp.routeIdx, next, 0)
				}
			})
		} else {
			tp.paused = true
			tp.pauseMedia()
		}
		return
	}
	tp.lastAt, tp.resume = at, at
	a.tvCheckpoint(false)
}

// --- Views ---

func (a *app) tvPlayerView(c *ui.Context, t *tvApp) {
	tp := t.player
	if tp == nil {
		return
	}
	winW, _ := c.Size()
	if !tp.drawerInit {
		tp.drawerOpen = winW >= rrPlayerDrawerDefaultMinW
		tp.drawerInit = true
	}
	if a.theater {
		ui.Row(c.Key("tv-player-row")).Grow(1).AlignItems(ui.Stretch).Children(func() {
			a.tvStage(c, t, tp)
			if tp.drawerOpen {
				a.theaterSide(c, "tv-theater-drawer", sideW(winW), func() { a.tvDrawer(c, t, tp, sideW(winW)) })
			}
		})
		return
	}
	inset := rrPageInset(winW)
	ui.Row(c.Key("tv-player-row")).Grow(1).MinHeight(0).Padding(6, inset, 16, inset).Gap(18).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c.Key("tv-watch-main")).Grow(1).MinWidth(0).MinHeight(0).Gap(12).AlignItems(ui.Stretch).Children(func() {
			a.tvStage(c, t, tp)
			a.tvWatchHeader(c, tp)
		})
		if tp.drawerOpen {
			a.tvDrawer(c, t, tp, sideW(winW))
		}
	})
}

func (a *app) tvWatchHeader(c *ui.Context, tp *tvPlayer) {
	ui.Row(c.Key("tv-watch-head")).Gap(10).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Gap(4).Grow(1).Shrink(1).MinWidth(0).Children(func() {
			ui.Text(c, tp.title()).FontSize(17).FontWeight(700).TextColor(pal.strong).SingleLine()
			var meta string
			if tp.live {
				meta = tvJoin(tp.channel.Group, fmt.Sprintf("线路 %d/%d", tp.lineIdx+1, len(tp.channel.URLs)))
			} else {
				ep, _ := tp.episode()
				route, _ := tp.route()
				meta = tvJoin(tp.site.Name, route.Flag, ep.Name, tp.vod.Year, tp.vod.Area)
			}
			ui.Text(c, meta).FontSize(12.5).TextColor(pal.muted).SingleLine()
		})
		if !tp.live {
			fav := ui.ButtonBase(c.Key("tv-fav")).Height(32).PaddingX(12).Gap(6).Radius(16).AlignItems(ui.Center).
				FocusRing(false).Label(onOff(tp.favorite, "取消收藏", "收藏"))
			fav.Background(onOff(fav.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, onOff(tp.favorite, pal.accent.Alpha(0.5), pal.pillBorder)).Children(func() {
				ui.Icon(c, onOff(tp.favorite, iconHeartFill, iconHeart)).Size(14, 14).TextColor(onOff(tp.favorite, pal.accent, pal.text))
				ui.Text(c, onOff(tp.favorite, "已收藏", "收藏")).FontSize(12.5).FontWeight(500).TextColor(pal.text).SingleLine()
			})
			if fav.Clicked() {
				a.tvToggleFavorite(tp)
			}
		}
		ext := ui.ButtonBase(c.Key("tv-ext-head")).Height(32).PaddingX(12).Gap(6).Radius(16).AlignItems(ui.Center).
			FocusRing(false).Label(a.tvHandoffLabel())
		ext.Background(onOff(ext.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder).Children(func() {
			ui.Icon(c, iconShare).Size(14, 14).TextColor(pal.text)
			ui.Text(c, a.tvHandoffLabel()).FontSize(12.5).FontWeight(500).TextColor(pal.text).SingleLine()
		})
		if ext.Clicked() {
			a.tvHandoff(tp)
		}
		if !tp.drawerOpen && iconButton(c.Key("tv-drawer-open"), iconLayers, 16, pal.muted, "展开侧栏").Clicked() {
			tp.drawerOpen = true
		}
	})
}

func (a *app) tvStage(c *ui.Context, t *tvApp, tp *tvPlayer) {
	radius := onOff(a.theater && !tp.drawerOpen, float32(0), 10)
	box := ui.Box(c.Key("tv-stage")).Grow(1).MinHeight(240).Clip().Radius(radius).Background(ui.RGB(0, 0, 0))
	if nativePlayer(tp.pl.vp) {
		box.Background(ui.Color{})
	}
	box.Children(func() {
		picture := ui.Box(c.Key("tv-picture")).Absolute().Top(0).Left(0).Right(0).Bottom(0).HandleInput(func(ev ui.InputEvent) bool {
			switch {
			case ev.Kind == ui.InputPointerDown && ev.Button == 0:
				return true
			case ev.Kind == ui.InputPointerUp && !ev.Canceled && ev.Button == 0:
				a.tvTogglePlay()
				return true
			}
			return false
		})
		bounds := box.Bounds()
		px, py, over := box.PointerPosition()
		overBar := over && bounds.H > 0 && py >= bounds.H-72
		pinned := tp.paused || tp.dragging || tp.loading || tp.errMsg != "" || tp.detailErr != "" ||
			tp.menuOpen() || overBar || tp.hud.overlayHovered
		wantControls, hideIn := tp.hud.want(tp.stageKey(), c.Now(), px, py, over, pinned)
		if hideIn > 0 {
			c.After(hideIn)
		}
		alpha := box.AnimateTo("tv-controls-alpha", onOff(wantControls, float32(1), 0), ui.Animation{Duration: 200 * time.Millisecond})
		if !wantControls {
			box.Cursor(ui.CursorNone)
			picture.Cursor(ui.CursorNone)
		}
		picture.Children(func() {
			if tp.pl.vp != nil {
				a.mainVideo.video(c, tp.pl.vp, false, ui.Element{}, radius).Fill().Fit(ui.Contain)
			}
			if !videoPictureReady(tp.pl.vp) && !tp.live && t.img != nil && tp.vod.CoverURL != "" {
				ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGB(0, 0, 0)).PassThrough().Children(func() {
					if bmp := t.img.get(tp.vod.CoverURL); bmp != nil {
						ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Contain).Opacity(0.5).PassThrough()
					}
				})
			}
			if tp.paused && tp.pl.vp != nil && tp.errMsg == "" {
				ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().Children(func() {
					ui.Icon(c, iconPlay).Size(60, 60).TextColor(white).Opacity(0.85)
				})
			}
		})

		at, dur := tp.at(), tp.duration()
		a.tvTick(tp, at, dur)
		if tp.pl.vp != nil && !tp.paused {
			c.After(250 * time.Millisecond)
		}

		a.tvSubtitleOverlay(c, tp, at, onOff(wantControls, float32(76), 28))
		a.tvStageStatus(c, tp)

		if a.theater && !a.fullScreen() {
			ui.Box(c.Key("tv-theater-drag")).Absolute().Top(0).Left(0).Right(0).Height(theaterDragH).DragWindow()
		}
		tp.hud.overlayHovered = a.tvStageTop(c, tp, alpha, wantControls)
		a.tvControls(c, tp, at, dur, bounds.W, alpha, wantControls)
	})
}

// tvSubtitleOverlay draws the external subtitle cue showing at at.
func (a *app) tvSubtitleOverlay(c *ui.Context, tp *tvPlayer, at time.Duration, bottom float32) {
	if tp.subIdx < 0 || len(tp.cues) == 0 || a.clear {
		return
	}
	text := tvbox.ActiveSubtitle(tp.cues, at)
	if text == "" {
		return
	}
	ui.Row(c.Key("tv-subtitle-layer")).Absolute().Left(48).Right(48).Bottom(bottom).
		Justify(ui.Center).AlignItems(ui.End).PassThrough().ZIndex(6).Children(func() {
		ui.Box(c.Key("tv-subtitle-pill")).MaxWidth(760).Padding(6, 14).Radius(10).
			Background(ui.RGBA(0, 0, 0, 0.62)).PassThrough().Children(func() {
			ui.Text(c, text).FontSize(17).FontWeight(600).TextColor(white).MaxLines(3).TextAlign(ui.Center).PassThrough()
		})
	})
}

// tvStageTop is the stage's top strip: title in 网页全屏, and the banner
// suggesting an external player for streams that need one.
func (a *app) tvStageTop(c *ui.Context, tp *tvPlayer, alpha float32, active bool) bool {
	hint := ""
	if tp.res != nil && !tp.hintDismissed && tp.errMsg == "" {
		hint = tp.res.NeedExternalHint
		if hint == "" && tp.res.Parse {
			hint = "这条线路来自解析接口，内置播放器可能无法播放；推荐用外部播放器打开"
		}
	}
	showTitle := !a.clear && (a.theater || a.fullScreen()) && (alpha > 0.01 || active)
	if hint == "" && !showTitle {
		return false
	}
	hovered := false
	padL, padR := a.windowButtonsInset(c, 16)
	col := ui.Column(c.Key("tv-stage-top")).Absolute().Top(0).Left(0).Right(0).Padding(12, padR, 12, padL).Gap(8).ZIndex(12)
	col.Children(func() {
		if showTitle {
			row := ui.Row(c.Key("tv-stage-title")).Gap(10).AlignItems(ui.Center).Opacity(alpha)
			if !active {
				row.PassThrough()
			}
			row.Children(func() {
				if a.theater {
					back := iconButton(c.Key("tv-theater-back"), iconBack, 18, white, "退出网页全屏")
					hovered = hovered || back.Hovered()
					if back.Clicked() {
						a.setFullScreen(false)
					}
				}
				ui.Text(c, tp.title()).FontSize(15).FontWeight(700).TextColor(white).SingleLine().Shrink(1).MinWidth(0)
				if ep, ok := tp.episode(); ok && !tp.live {
					ui.Row(c).Height(24).PaddingX(9).Radius(12).AlignItems(ui.Center).Background(ui.RGBA(255, 255, 255, 0.16)).Children(func() {
						ui.Text(c, ep.Name).FontSize(12).FontWeight(600).TextColor(white).SingleLine().MaxWidth(240)
					})
				}
			})
		}
		if hint != "" {
			banner := ui.Row(c.Key("tv-ext-hint")).AlignSelf(ui.Center).MaxWidth(640).Padding(8, 8, 8, 14).Gap(10).Radius(12).
				AlignItems(ui.Center).Background(ui.RGBA(20, 18, 32, 0.72)).Border(1, ui.RGBA(255, 255, 255, 0.14))
			hovered = hovered || banner.Hovered()
			banner.Children(func() {
				ui.Icon(c, iconInfo).Size(15, 15).TextColor(pal.accent)
				ui.Text(c, hint).FontSize(12.5).TextColor(white).MaxLines(2).Grow(1).Shrink(1).MinWidth(0)
				if tvPrimaryButton(c, "tv-ext-hint-go", a.tvHandoffLabel(), 28) {
					a.tvHandoff(tp)
				}
				if iconButton(c.Key("tv-ext-hint-close"), iconClose, 12, ui.RGBA(255, 255, 255, 0.7), "关闭提示").Clicked() {
					tp.hintDismissed = true
				}
			})
		}
	})
	return hovered
}

func (a *app) tvStageStatus(c *ui.Context, tp *tvPlayer) {
	errMsg := tp.errMsg
	if errMsg == "" && tp.pl.vp != nil && tp.pl.vp.Err() != nil && !errors.Is(tp.pl.vp.Err(), io.EOF) {
		errMsg = "播放失败：" + tp.pl.vp.Err().Error()
	}
	if errMsg == "" && tp.detailErr != "" {
		errMsg = tp.detailErr
	}
	if errMsg != "" {
		ui.Column(c.Key("tv-player-err")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().Padding(24).Gap(14).
			Background(ui.RGBA(0, 0, 0, 0.7)).ZIndex(14).Children(func() {
			ui.Text(c, errMsg).FontSize(13.5).TextColor(white).MaxLines(4).TextAlign(ui.Center).MaxWidth(520)
			if tp.qrApp != "" {
				ui.Text(c, "这个片源要先登录网盘：点「重新扫码」，用"+tvScanApp(tp.qrApp)+" 扫一扫，登录后关掉弹窗就会重新播放").
					FontSize(12.5).TextColor(white.Alpha(0.75)).MaxLines(3).TextAlign(ui.Center).MaxWidth(520)
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				if tp.qrApp != "" {
					// 饭太硬's spider shows its code once per engine run when playing; its
					// config center's login list gives a fresh one any time.
					busy := a.tv.netdiskBusy
					if tvPrimaryButton(c, "tv-err-rescan", onOff(busy, "打开中…", "重新扫码"), 32) && !busy {
						if _, ok := tvConfigCenterSite(a.tv); ok {
							a.tvOpenNetdiskLogin(tp.qrApp, tp)
						} else {
							a.tvRetry(tp)
						}
					}
				} else if a.tv != nil && a.tv.quarkAuth() != nil {
					prov := tvDetectPanProvider(errMsg)
					relogin := tvNeedsPanRelogin(errMsg)
					switch {
					case prov == "config":
						if tvPrimaryButton(c, "tv-err-pan-cfg", "打开内置配置中心", 32) {
							a.tvOpenPanLogin("config")
						}
					case prov != "" && relogin:
						p := tvPanProviderByID(prov)
						if tvPrimaryButton(c, "tv-err-pan-relogin", "切换"+p.name+"账号", 32) {
							a.tvResetAndOpenPanLogin(prov)
						}
					case prov != "":
						p := tvPanProviderByID(prov)
						if tvPrimaryButton(c, "tv-err-pan", "登录"+p.name, 32) {
							a.tvOpenPanLogin(prov)
						}
					case tvNeedsNetdiskLogin(errMsg):
						if tvPrimaryButton(c, "tv-err-pan-cfg", "打开内置配置中心", 32) {
							a.tvOpenPanLogin("config")
						}
					}
				}
				if tp.streamURL() != "" && tvPrimaryButton(c, "tv-err-ext", a.tvHandoffLabel(), 32) {
					a.tvHandoff(tp)
				}
				if ui.Button(c.Key("tv-err-retry"), "重试").Clicked() {
					a.tvRetry(tp)
				}
				if !tp.live && len(tp.detail.Routes) > 1 && ui.Button(c.Key("tv-err-route"), "换线路").Clicked() {
					tp.drawerOpen, tp.drawerTab = true, tvDrawerEpisodes
				}
				if len(tp.altSources) > 1 && ui.Button(c.Key("tv-err-alt"), "换片源").Clicked() {
					tp.drawerOpen, tp.drawerTab = true, tvDrawerEpisodes
				}
			})
		})
		return
	}
	if tp.seekWait.spinning(c, tp.pl.vp != nil && !tp.paused && !tp.finished, tp.currentPos()) {
		seekSpinner(c, "tv-seek-wait")
	}
	if tp.loading || tp.detailLoading {
		ui.Column(c.Key("tv-player-loading")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().ZIndex(13).Children(func() {
			ui.Row(c).Padding(10, 16).Radius(10).Background(ui.RGBA(0, 0, 0, 0.62)).PassThrough().Children(func() {
				ui.Text(c, tvFirst(tp.status, "正在载入影片详情…")).FontSize(13).TextColor(white).PassThrough()
			})
		})
	}
}

const (
	tvBarDrawer = iota
	tvBarNav
	tvBarStream
	tvBarSub
	tvBarSpeed
	tvBarCast
	tvBarSkip
	tvBarExt
)

const tvBarBase = 20 + 32 + 110 + 32 + 32 + 32 + 5*4 + 8

func (a *app) tvControls(c *ui.Context, tp *tvPlayer, at, dur time.Duration, w, alpha float32, active bool) {
	if alpha <= 0.01 && !active {
		return
	}
	multi := !tp.live && len(tp.episodes()) > 1
	streams := (tp.res != nil && len(tp.res.Streams) > 1) || (tp.live && len(tp.channel.URLs) > 1)
	subs := !tp.live || (tp.res != nil && len(tp.res.Subs) > 0) // VOD can always search online
	show := fitBar(w-a.fitWidth(c, tp.pl.vp, w), tvBarBase, []float32{
		tvBarDrawer: 61,
		tvBarNav:    onOff(multi, float32(70), 0),
		tvBarStream: onOff(streams, float32(82), 0),
		tvBarSub:    onOff(subs, float32(64), 0),
		tvBarSpeed:  onOff(!tp.live, float32(49), 0),
		tvBarCast:   onOff(tp.cast != nil, float32(62), 49),
		tvBarSkip:   onOff(!tp.live, float32(74), 0),
		tvBarExt:    110,
	})
	col := ui.Column(c.Key("tv-controls")).Absolute().Left(0).Right(0).Bottom(0).
		Opacity(alpha).Translate(0, (1-alpha)*8).Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.65), 180)
	if !active {
		col.PassThrough()
	}
	col.Children(func() {
		if !tp.live {
			a.tvProgress(c, tp, at, dur)
		}
		ui.Row(c).Height(44).PaddingX(10).Gap(4).AlignItems(ui.Center).Children(func() {
			icon, label := onOff(tp.paused, iconPlay, iconPause), onOff(tp.paused, "播放", "暂停")
			if iconButton(c.Key("tv-toggle"), icon, 16, white, label).Clicked() {
				a.tvTogglePlay()
			}
			if multi && show[tvBarNav] {
				n := len(tp.episodes())
				prev := iconButton(c.Key("tv-prev-ep"), iconBack, 15, onOff(tp.epIdx > 0, white, vid.faint), "上一集")
				if tp.epIdx <= 0 {
					prev.Disabled(true)
				} else if prev.Clicked() {
					a.tvStepEpisode(-1)
				}
				next := iconButton(c.Key("tv-next-ep"), iconNext, 15, onOff(tp.epIdx+1 < n, white, vid.faint), "下一集")
				if tp.epIdx+1 >= n {
					next.Disabled(true)
				} else if next.Clicked() {
					a.tvStepEpisode(1)
				}
			}
			if tp.live {
				ui.Row(c).Height(22).PaddingX(8).Gap(5).Radius(11).Margin(0, 6, 0, 4).AlignItems(ui.Center).Background(ui.RGBA(255, 59, 48, 0.85)).Children(func() {
					ui.Box(c).Size(6, 6).Radius(3).Background(white)
					ui.Text(c, "直播").FontSize(11.5).FontWeight(700).TextColor(white).SingleLine()
				})
			} else {
				shown := at
				if tp.dragging {
					shown = time.Duration(float64(dur) * float64(tp.dragAt))
				}
				ui.Text(c, biliClock(shown)+" / "+biliClock(dur)).FontSize(12).FontWeight(500).
					TextColor(ui.RGBA(255, 255, 255, 0.85)).Margin(0, 6, 0, 4).SingleLine()
			}
			ui.Box(c).Grow(1)
			if show[tvBarExt] && chip(c.Key("tv-ext"), a.tvHandoffLabel(), true).Clicked() {
				a.tvHandoff(tp)
			}
			if show[tvBarCast] {
				a.tvCastMenu(c, tp)
			}
			if streams && show[tvBarStream] {
				a.tvStreamMenu(c, tp)
			}
			if subs && show[tvBarSub] {
				a.tvSubMenu(c, tp)
			}
			if !tp.live && show[tvBarSpeed] {
				a.tvSpeedMenu(c, tp)
			}
			if !tp.live && show[tvBarSkip] {
				a.tvSkipMenu(c, tp, at, dur)
			}
			a.tvVolumeButton(c, tp)
			a.fitButton(c, "tv-fit", tp.pl.vp, w)
			if iconButton(c.Key("tv-theater"), onOff(a.theater && !a.fullScreen(), iconUnfill, iconFillWindow), 16, white, onOff(a.theater && !a.fullScreen(), "退出网页全屏", "网页全屏")).Clicked() {
				a.toggleTheater()
			}
			full := a.fullScreen()
			if iconButton(c.Key("tv-full"), onOff(full, iconShrink, iconExpand), 16, white, onOff(full, "退出全屏", "全屏")).Clicked() {
				a.toggleFullScreen()
			}
			if show[tvBarDrawer] && chip(c.Key("tv-drawer-toggle"), onOff(tp.drawerOpen, "收起栏", "展开栏"), tp.drawerOpen).Label("切换侧栏").Clicked() {
				tp.drawerOpen = !tp.drawerOpen
			}
		})
	})
}

func (a *app) tvProgress(c *ui.Context, tp *tvPlayer, at, dur time.Duration) {
	bar := ui.Box(c.Key("tv-progress")).Height(18).Margin(0, 12).Cursor(ui.CursorPointer).Label("进度")
	w := bar.Bounds().W
	frac := func(x float32) float32 {
		if w <= 0 {
			return 0
		}
		return max(0, min(1, x/w))
	}
	bar.HandleInput(func(ev ui.InputEvent) bool {
		switch {
		case ev.Kind == ui.InputPointerDown && ev.Button == 0 && dur > 0 && tp.pl.vp != nil:
			tp.dragging, tp.dragAt = true, frac(ev.X)
			return true
		case ev.Kind == ui.InputPointerMove && tp.dragging:
			tp.dragAt = frac(ev.X)
			return true
		case ev.Kind == ui.InputPointerUp && tp.dragging:
			tp.dragging = false
			if !ev.Canceled {
				a.tvSeek(tp, time.Duration(float64(dur)*float64(frac(ev.X))))
			}
			return true
		}
		return false
	})
	px, _, over := bar.PointerPosition()
	hot := over || tp.dragging
	pointer := onOff(tp.dragging, tp.dragAt, frac(px))
	bar.Draw(func(p *ui.Painter, rect ui.Rect) {
		f := float32(0)
		switch {
		case tp.dragging:
			f = tp.dragAt
		case dur > 0:
			f = min(1, float32(tp.at())/float32(dur))
			if !tp.paused && tp.pl.vp != nil {
				p.AnimationFrameRate(progressFPS)
			}
		}
		h := onOff(hot, float32(5), 3)
		y := rect.Y + rect.H/2 - h/2
		p.Fill(ui.Rect{X: rect.X - 1, Y: y - 1, W: rect.W + 2, H: h + 2}, ui.RGBA(0, 0, 0, 0.25), h/2+1)
		p.Fill(ui.Rect{X: rect.X, Y: y, W: rect.W, H: h}, ui.RGBA(255, 255, 255, 0.3), h/2)
		if hot && !tp.dragging && pointer > f {
			p.Fill(ui.Rect{X: rect.X, Y: y, W: rect.W * pointer, H: h}, ui.RGBA(255, 255, 255, 0.5), h/2)
		}
		p.Fill(ui.Rect{X: rect.X, Y: y, W: rect.W * f, H: h}, pal.accent, h/2)
		if hot {
			const k = 13
			p.Fill(ui.Rect{X: rect.X + rect.W*f - k/2, Y: y + h/2 - k/2, W: k, H: k}, white, k/2)
		}
	})
	if hot && dur > 0 && w > 0 {
		bar.Children(func() {
			const tipW = float32(60)
			x := max(0, min(w-tipW, w*pointer-tipW/2))
			ui.Box(c.Key("tv-tip")).Absolute().Bottom(20).Left(x).Width(tipW).Height(24).Radius(6).Center().
				Background(ui.RGBA(0, 0, 0, 0.78)).PassThrough().Children(func() {
				ui.Text(c, biliClock(time.Duration(float64(dur)*float64(pointer)))).FontSize(11.5).FontWeight(600).TextColor(white).SingleLine()
			})
		})
	}
}

func (tp *tvPlayer) menuOpen() bool {
	return tp.speedOpen || tp.volumeOpen || tp.streamOpen || tp.subMenuOpen || tp.skipOpen || tp.castOpen
}

func (a *app) tvCloseMenus(tp *tvPlayer) {
	tp.speedOpen, tp.volumeOpen, tp.streamOpen, tp.subMenuOpen = false, false, false, false
	tp.skipOpen, tp.castOpen = false, false
}

// --- 片头 / 片尾 ---

var tvSkipPresets = []int{0, 30, 60, 90, 120}

func tvSec(n int) time.Duration { return time.Duration(n) * time.Second }

// tvClock is m:ss, as in 「已跳过片头 1:30」.
func tvClock(d time.Duration) string {
	s := int(d / time.Second)
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// tvSetSkip saves the title's intro/outro rule; it applies from the next
// episode opened, and to the outro of this one.
func (a *app) tvSetSkip(tp *tvPlayer, rule tvbox.SkipRule) {
	t := a.tv
	if t == nil || t.store == nil || tp == nil || tp.live {
		return
	}
	st, err := t.store.SetSkipRule(tp.site.Key, tp.vod.ID, rule)
	if err != nil {
		a.toast = "保存失败：" + err.Error()
		return
	}
	t.state, tp.skip = st, rule
	switch {
	case rule.IntroSec == 0 && rule.OutroSec == 0:
		a.toast = "已关闭跳过片头片尾"
	default:
		a.toast = tvJoin(onOff(rule.IntroSec > 0, "片头 "+tvClock(tvSec(rule.IntroSec)), ""), onOff(rule.OutroSec > 0, "片尾 "+tvClock(tvSec(rule.OutroSec)), "")) + "，整部影片生效"
	}
}

func (a *app) tvSkipMenu(c *ui.Context, tp *tvPlayer, at, dur time.Duration) {
	on := tp.skip.IntroSec > 0 || tp.skip.OutroSec > 0
	btn := chip(c.Key("tv-skip"), "片头片尾", on)
	if btn.Clicked() {
		open := !tp.skipOpen
		a.tvCloseMenus(tp)
		tp.skipOpen = open
	}
	barMenu(c, "tv-skip-menu", btn, &tp.skipOpen, 256, func() {
		for _, row := range []struct {
			name  string
			sec   int
			apply func(int) tvbox.SkipRule
		}{
			{"片头", tp.skip.IntroSec, func(s int) tvbox.SkipRule { return tvbox.SkipRule{IntroSec: s, OutroSec: tp.skip.OutroSec} }},
			{"片尾", tp.skip.OutroSec, func(s int) tvbox.SkipRule { return tvbox.SkipRule{IntroSec: tp.skip.IntroSec, OutroSec: s} }},
		} {
			ui.Row(c.Key("tv-skip-row:" + row.name)).Height(30).PaddingX(6).Gap(2).AlignItems(ui.Center).Children(func() {
				ui.Text(c, row.name+onOff(row.sec > 0, " "+tvClock(tvSec(row.sec)), "")).FontSize(12.5).FontWeight(600).TextColor(vid.text).Width(68).SingleLine()
				for _, s := range tvSkipPresets {
					label := onOff(s == 0, "关", strconv.Itoa(s)+"s")
					b := ui.ButtonBase(c.Key(fmt.Sprintf("tv-skip:%s:%d", row.name, s))).Height(24).PaddingX(6).Radius(6).Center().
						FocusRing(false).Label(row.name + " " + label)
					if b.Hovered() {
						b.Background(vid.press)
					}
					b.Children(func() {
						ui.Text(c, label).FontSize(12).FontWeight(onOff(s == row.sec, 700, 500)).TextColor(onOff(s == row.sec, vid.accent, vid.text)).SingleLine()
					})
					if b.Clicked() {
						a.tvSetSkip(tp, row.apply(s))
					}
				}
			})
		}
		known := dur > 0 && tp.pl.vp != nil
		intro := choice(c, "以当前进度设为片头"+onOff(known, "（"+tvClock(at)+"）", ""), false)
		if !known {
			intro.Disabled(true)
		} else if intro.Clicked() {
			tp.skipOpen = false
			a.tvSetSkip(tp, tvbox.SkipRule{IntroSec: int(at / time.Second), OutroSec: tp.skip.OutroSec})
		}
		outro := choice(c, "以剩余时间设为片尾"+onOff(known, "（"+tvClock(dur-at)+"）", ""), false)
		if !known {
			outro.Disabled(true)
		} else if outro.Clicked() {
			tp.skipOpen = false
			a.tvSetSkip(tp, tvbox.SkipRule{IntroSec: tp.skip.IntroSec, OutroSec: int((dur - at) / time.Second)})
		}
	})
}

// --- DLNA 投屏 ---

// tvCastBackend is how MyTV reaches LAN renderers; tests swap it.
type tvCastBackend struct {
	discover func(context.Context) ([]tvbox.CastDevice, error)
	play     func(ctx context.Context, dev tvbox.CastDevice, mediaURL, title string) error
	stop     func(context.Context, tvbox.CastDevice) error
	expose   func(ctx context.Context, src string, opts media.StreamOptions, vod bool, host string) (string, func(), error)
}

var tvCastDefault = tvCastBackend{
	discover: tvbox.DiscoverCastDevices,
	play:     tvbox.CastPlay,
	stop:     tvbox.CastStop,
	expose:   media.ExposeLANProxy,
}

// tvCast is a player's DLNA session: the renderer, the stream it was sent
// (another one means sending again), and the LAN proxy serving it.
type tvCast struct {
	dev     tvbox.CastDevice
	src     string
	release func()
	pending bool // proxy + CastPlay in flight
	gen     int
}

func (c *tvCast) releaseProxy() {
	if c != nil && c.release != nil {
		c.release()
		c.release = nil
	}
}

// tvCastScan looks for renderers on the LAN, keeping the last list meanwhile.
func (a *app) tvCastScan() {
	t := a.tv
	if t == nil || t.castScanning {
		return
	}
	t.castScanGen++
	gen, discover := t.castScanGen, t.castBackend.discover
	t.castScanning, t.castErr = true, ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		devs, err := discover(ctx)
		cancel()
		a.post(func() {
			if a.tv != t || t.castScanGen != gen {
				return
			}
			t.castScanning = false
			if err != nil && len(devs) == 0 {
				t.castErr = "扫描失败：" + err.Error()
				return
			}
			t.castDevices = devs
		})
	}()
}

// tvCastTo sends tp's stream to dev through a LAN proxy (headers, ad
// filtering) and pauses the built-in player.
func (a *app) tvCastTo(tp *tvPlayer, dev tvbox.CastDevice) {
	t := a.tv
	if t == nil || tp == nil {
		return
	}
	src := tp.streamURL()
	if src == "" {
		a.toast = "还没有可投屏的地址"
		return
	}
	gen := 1
	if prev := tp.cast; prev != nil {
		prev.releaseProxy()
		gen = prev.gen + 1
	}
	tp.cast = &tvCast{dev: dev, src: src, pending: true, gen: gen}
	if tp.pl.vp != nil && !tp.paused {
		tp.paused = true
		a.tvCheckpoint(true)
		tp.pauseMedia()
	}
	title := tp.title()
	if ep, ok := tp.episode(); ok && !tp.live {
		title = tvJoin(title, ep.Name)
	}
	vod := !tp.live
	opts := media.StreamOptions{Headers: tp.headers(), FilterAds: vod && t.state.AdsFiltered()}
	if t.svc != nil {
		opts.Client = t.svc.MediaClient()
	}
	be := t.castBackend
	a.toast = "正在投屏到 " + dev.Name + "…"
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		target, release := src, func() {}
		if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
			if u, rel, err := be.expose(ctx, src, opts, vod, dev.Host); err == nil {
				target, release = u, rel
			}
		}
		err := be.play(ctx, dev, target, title)
		a.post(func() {
			if a.tv != t || t.player != tp || tp.cast == nil || tp.cast.gen != gen {
				release()
				return
			}
			tp.cast.pending = false
			if err != nil {
				release()
				tp.cast = nil
				a.toast = "投屏失败：" + err.Error()
				return
			}
			tp.cast.release = release
			a.toast = "已投屏到 " + dev.Name
		})
	}()
}

// tvCastStop ends tp's DLNA session: frees the LAN proxy and tells the
// renderer to stop.
func (a *app) tvCastStop(tp *tvPlayer) {
	if tp == nil || tp.cast == nil || a.tv == nil {
		return
	}
	c := tp.cast
	tp.cast = nil
	c.releaseProxy()
	stop := a.tv.castBackend.stop
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = stop(ctx, c.dev)
		cancel()
	}()
}

func (a *app) tvCastMenu(c *ui.Context, tp *tvPlayer) {
	t := a.tv
	btn := chip(c.Key("tv-cast"), onOff(tp.cast != nil, "投屏中", "投屏"), tp.cast != nil)
	if btn.Clicked() {
		open := !tp.castOpen
		a.tvCloseMenus(tp)
		tp.castOpen = open
		if open {
			a.tvCastScan()
		}
	}
	barMenu(c, "tv-cast-menu", btn, &tp.castOpen, 232, func() {
		ui.Row(c.Key("tv-cast-head")).Height(30).PaddingX(8).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "投屏到电视").FontSize(12.5).FontWeight(700).TextColor(vid.text).Grow(1).SingleLine()
			re := ui.ButtonBase(c.Key("tv-cast-rescan")).Height(24).PaddingX(8).Radius(6).Center().FocusRing(false).Label("重新扫描")
			if re.Hovered() {
				re.Background(vid.press)
			}
			re.Children(func() {
				ui.Text(c, onOff(t.castScanning, "扫描中…", "重新扫描")).FontSize(12).TextColor(vid.accent).SingleLine()
			})
			if t.castScanning {
				re.Disabled(true)
			} else if re.Clicked() {
				a.tvCastScan()
			}
		})
		devs := t.castDevices
		if cur := tp.cast; cur != nil && !slices.ContainsFunc(devs, func(d tvbox.CastDevice) bool { return d.ID == cur.dev.ID }) {
			devs = append([]tvbox.CastDevice{cur.dev}, devs...)
		}
		for _, d := range devs {
			cur := tp.cast != nil && tp.cast.dev.ID == d.ID
			name := tvFirst(d.Name, d.Host, d.ID)
			if cur && tp.cast.pending {
				name += "（连接中…）"
			}
			if choice(c.Key("tv-cast-dev:"+d.ID), name, cur).Clicked() && !cur {
				tp.castOpen = false
				a.tvCastTo(tp, d)
			}
		}
		switch {
		case t.castErr != "":
			ui.Text(c, t.castErr).FontSize(12).TextColor(vid.faint).MaxLines(3).Padding(6, 8)
		case len(devs) == 0 && t.castScanning:
			ui.Text(c, "正在搜索局域网里的电视…").FontSize(12).TextColor(vid.faint).Padding(6, 8)
		case len(devs) == 0:
			ui.Text(c, "没有发现可投屏的设备，确认电视和电脑在同一局域网").FontSize(12).TextColor(vid.faint).MaxLines(3).Padding(6, 8)
		}
		if tp.cast != nil && choice(c, "断开投屏", false).Clicked() {
			tp.castOpen = false
			name := tp.cast.dev.Name
			a.tvCastStop(tp)
			a.toast = "已断开「" + name + "」的投屏"
		}
	})
}

// tvStreamMenu picks a quality of the episode, or a live line.
func (a *app) tvStreamMenu(c *ui.Context, tp *tvPlayer) {
	var labels []string
	cur := 0
	if tp.live {
		for i := range tp.channel.URLs {
			labels = append(labels, fmt.Sprintf("线路 %d", i+1))
		}
		cur = tp.lineIdx
	} else {
		for i, s := range tp.res.Streams {
			labels = append(labels, tvFirst(s.Label, fmt.Sprintf("画质 %d", i+1)))
		}
		cur = tp.streamIdx
	}
	if cur < 0 || cur >= len(labels) {
		cur = 0
	}
	btn := chip(c.Key("tv-stream"), labels[cur], true)
	btn.Label(onOff(tp.live, "线路：", "画质：") + labels[cur])
	if btn.Clicked() {
		open := !tp.streamOpen
		a.tvCloseMenus(tp)
		tp.streamOpen = open
	}
	barMenu(c, "tv-stream-menu", btn, &tp.streamOpen, 150, func() {
		for i, l := range labels {
			if choice(c, l, i == cur).Clicked() {
				tp.streamOpen = false
				if tp.live {
					a.tvSelectLine(tp, i)
				} else {
					a.tvSelectStream(tp, i)
				}
			}
		}
	})
}

func (a *app) tvSubMenu(c *ui.Context, tp *tvPlayer) {
	label := onOff(tp.subIdx >= 0, "字幕", "字幕关")
	btn := chip(c.Key("tv-sub"), label, tp.subIdx >= 0)
	btn.Label("字幕：" + label)
	if btn.Clicked() {
		open := !tp.subMenuOpen
		a.tvCloseMenus(tp)
		tp.subMenuOpen = open
	}
	barMenu(c, "tv-sub-menu", btn, &tp.subMenuOpen, 180, func() {
		if choice(c, "关闭字幕", tp.subIdx < 0).Clicked() {
			tp.subMenuOpen = false
			a.tvLoadSubtitle(tp, -1)
		}
		var subs []tvbox.SubtitleTrack
		if tp.res != nil {
			subs = tp.res.Subs
		}
		labels := make(map[string]int, len(subs)) // choice keys by label
		for i, s := range subs {
			label := tvSubtitleLabel(s, i)
			if labels[label]++; labels[label] > 1 {
				label = fmt.Sprintf("%s (%d)", label, labels[label])
			}
			if choice(c, label, i == tp.subIdx).Clicked() {
				tp.subMenuOpen = false
				if i != tp.subIdx {
					a.tvLoadSubtitle(tp, i)
				}
			}
		}
		if !tp.live && a.tv != nil && a.tv.extra() != nil {
			if choice(c, onOff(tp.onlineSubLoading, "搜索中…", "在线搜索字幕"), false).Clicked() {
				a.tvSearchOnlineSubs(tp)
			}
		}
	})
}

func (a *app) tvSpeedMenu(c *ui.Context, tp *tvPlayer) {
	sp := a.playSpeed()
	label := "倍速"
	if math.Abs(sp-1) > 0.01 {
		label = strconv.FormatFloat(sp, 'f', -1, 64) + "x"
	}
	btn := chip(c.Key("tv-speed"), label, math.Abs(sp-1) > 0.01)
	btn.Label("倍速：" + label)
	if btn.Clicked() {
		open := !tp.speedOpen
		a.tvCloseMenus(tp)
		tp.speedOpen = open
	}
	barMenu(c, "tv-speed-menu", btn, &tp.speedOpen, 84, func() {
		for _, s := range rrPlayerSpeeds {
			if choice(c, strconv.FormatFloat(s, 'f', -1, 64)+"x", math.Abs(s-sp) < 0.01).Clicked() {
				tp.speedOpen = false
				a.setSpeed(s)
			}
		}
	})
}

func (a *app) tvVolumeButton(c *ui.Context, tp *tvPlayer) {
	btn := iconButton(c.Key("tv-volume"), onOff(a.muted || a.volume == 0, iconMuted, iconVolume), 17, white, "音量")
	if btn.Clicked() {
		open := !tp.volumeOpen
		a.tvCloseMenus(tp)
		tp.volumeOpen = open
	}
	barMenu(c, "tv-volume-menu", btn, &tp.volumeOpen, 48, func() {
		ui.Text(c, fmt.Sprint(int(math.Round(a.loudness()*100)))).FontSize(12).TextColor(vid.text).AlignSelf(ui.Center).Margin(4, 0)
		const knob, track = 14, 4
		v := onOff(a.muted, 0, a.volume)
		sl := ui.SliderBase(c.Key("tv-volume-slider"), &v, 0, 1).Vertical().Size(knob+12, 110).PaddingY(knob / 2).Step(0.01).
			AlignSelf(ui.Center).FocusRing(false).Label("音量大小")
		if sl.Changed() {
			a.setVolume(v, false)
		}
		sl.Draw(func(p *ui.Painter, rect ui.Rect) {
			top, foot := rect.Y+knob/2, rect.Y+rect.H-knob/2
			x := rect.X + (rect.W-track)/2
			y := foot - (foot-top)*float32(v)
			p.Fill(ui.Rect{X: x, Y: top - track/2, W: track, H: foot - top + track}, ui.RGBA(255, 255, 255, 0.2), track/2)
			p.Fill(ui.Rect{X: x, Y: y, W: track, H: foot - y + track/2}, pal.accent, track/2)
			p.Fill(ui.Rect{X: rect.X + (rect.W-knob)/2, Y: y - knob/2, W: knob, H: knob}, white, knob/2)
		})
		m := iconButton(c.Key("tv-mute"), onOff(a.muted, iconMuted, iconVolume), 15, vid.text, onOff(a.muted, "取消静音", "静音")).AlignSelf(ui.Center)
		if m.Clicked() {
			if a.volume == 0 {
				a.volume = 0.5
			}
			a.setVolume(a.volume, !a.muted)
		}
	})
}

// --- Right drawer ---

func (a *app) tvDrawer(c *ui.Context, t *tvApp, tp *tvPlayer, width float32) {
	ui.Column(c.Key("tv-drawer")).Width(width).MinHeight(0).Radius(12).Clip().
		Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
		ui.Row(c.Key("tv-drawer-head")).Padding(12, 12, 12, 16).Gap(10).AlignItems(ui.Center).Children(func() {
			if !tp.live && tp.vod.CoverURL != "" {
				ui.Box(c).Size(44, 62).Radius(6).Clip().Background(pal.well).Shrink(0).Children(func() {
					if t.img != nil {
						if bmp := t.img.getSized(tp.vod.CoverURL, thumbEdge); bmp != nil {
							ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
						}
					}
				})
			}
			ui.Column(c).Gap(3).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				ui.Text(c, onOff(tp.live, tvFirst(tp.channel.Group, "直播频道"), tp.title())).FontSize(14).FontWeight(700).TextColor(pal.strong).SingleLine()
				sub := tp.sourceLabel()
				if tp.live {
					sub = fmt.Sprintf("%d 个频道", len(t.liveChannels()))
				}
				ui.Text(c, sub).FontSize(12).TextColor(pal.muted).SingleLine()
			})
			if iconButton(c.Key("tv-drawer-close"), iconClose, 14, pal.muted, "收起侧栏").Clicked() {
				tp.drawerOpen = false
			}
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
		if tp.live {
			a.tvLiveDrawerBody(c, t, tp)
			return
		}
		ui.Row(c.Key("tv-drawer-tabs")).Height(42).PaddingX(14).Gap(16).AlignItems(ui.Center).Children(func() {
			epLbl := "选集"
			if n := len(tp.episodes()); n > 0 {
				epLbl = fmt.Sprintf("选集 %d", n)
			}
			if a.rrUnderlineTab(c, "tv-dtab:ep", epLbl, tp.drawerTab == tvDrawerEpisodes) {
				tp.drawerTab = tvDrawerEpisodes
			}
			if a.rrUnderlineTab(c, "tv-dtab:detail", "详情", tp.drawerTab == tvDrawerDetail) {
				tp.drawerTab = tvDrawerDetail
			}
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
		if tp.drawerTab == tvDrawerDetail {
			a.tvDetailBody(c, t, tp)
		} else {
			a.tvEpisodesBody(c, tp)
		}
	})
}

// tvAltSources is the 片源 row: the same title elsewhere, one click away.
func (a *app) tvAltSources(c *ui.Context, tp *tvPlayer) {
	if len(tp.altSources) < 2 {
		return
	}
	siteCounts := make(map[string]int, len(tp.altSources))
	for _, v := range tp.altSources {
		siteCounts[v.SiteKey]++
	}
	siteSeen := make(map[string]int, len(tp.altSources))
	ui.Column(c.Key("tv-alts")).Padding(10, 14, 2, 14).Gap(6).Children(func() {
		ui.Text(c, fmt.Sprintf("片源 (%d)", len(tp.altSources))).FontSize(11.5).FontWeight(600).TextColor(pal.faint)
		ui.Row(c.Key("tv-alts-wrap")).Wrap().Gap(6).Children(func() {
			for i, v := range tp.altSources {
				label := tvFirst(v.SiteName, v.SiteKey)
				if siteCounts[v.SiteKey] > 1 {
					siteSeen[v.SiteKey]++
					suffix := strings.TrimSpace(v.Remarks)
					if suffix == "" || len([]rune(suffix)) > 8 {
						suffix = fmt.Sprintf("%d", siteSeen[v.SiteKey])
					}
					label += " · " + suffix
				}
				if a.rrPill(c, fmt.Sprintf("tv-alt:%d", i), label, i == tp.altIdx) {
					a.tvSwitchAltSource(tp, i)
				}
			}
		})
	})
}

// tvMovyRow is the 4K 海外源 switch above 片源 and 线路.
func (a *app) tvMovyRow(c *ui.Context, tp *tvPlayer) {
	if tp.live || a.tv == nil || a.tv.extra() == nil {
		return
	}
	ui.Row(c.Key("tv-movy")).Padding(10, 14, 0, 14).Gap(8).Children(func() {
		if !tp.movy4K {
			a.rrPill(c, "tv-movy-site", "站内源", true)
		} else if a.rrPill(c, "tv-movy-site", "站内源", false) {
			a.tvBackToSiteSource(tp)
		}
		switch {
		case tp.movyLoading:
			a.rrPill(c, "tv-movy-btn", "匹配 4K 中…", true)
		default:
			if a.rrPill(c, "tv-movy-btn", "4K 海外源", tp.movy4K) {
				a.tvSwitchMovy4K(tp)
			}
		}
		a.tvMovyNodePicker(c, tp)
	})
}

// tvMovyNodePicker chooses the upstream server: 自动 races the nodes in
// priority order, a pinned node is tried alone — the reference client's
// manual server pick. Repicking mid-4K reopens the stream where it was.
func (a *app) tvMovyNodePicker(c *ui.Context, tp *tvPlayer) {
	label := "自动"
	if tp.movyNode != "" {
		label = tp.movyNode
	}
	if tp.movy4K && tp.movyNode == "" && a.movyOf(tp) != "" {
		label = "自动·" + a.movyOf(tp)
	}
	btn := chip(c.Key("tv-movy-node"), label, tp.movyNode != "")
	btn.Label("服务器：" + label).Height(26)
	if btn.Clicked() {
		open := !tp.movyNodeOpen
		tp.movyNodeOpen = open
	}
	barMenu(c, "tv-movy-node-menu", btn, &tp.movyNodeOpen, 130, func() {
		pick := func(node string) {
			tp.movyNodeOpen = false
			if node == tp.movyNode {
				return
			}
			tp.movyNode = node
			if tp.movy4K {
				a.tvSwitchMovy4K(tp)
			}
		}
		if choice(c, "自动", tp.movyNode == "").Clicked() {
			pick("")
		}
		for _, p := range tvbox.MovyProviders() {
			if choice(c, p, tp.movyNode == p).Clicked() {
				pick(p)
			}
		}
	})
}

// movyOf names the node serving the current 4K picture, or "" off it.
func (a *app) movyOf(tp *tvPlayer) string {
	if tp == nil || !tp.movy4K {
		return ""
	}
	return tp.movyNodeUsed
}

func (a *app) tvEpisodesBody(c *ui.Context, tp *tvPlayer) {
	a.tvMovyRow(c, tp)
	a.tvAltSources(c, tp)
	if len(tp.detail.Routes) == 0 {
		ui.Column(c.Key("tv-ep-empty")).Grow(1).Center().Padding(20).Children(func() {
			switch {
			case tp.detailLoading:
				ui.Text(c, "正在载入选集…").FontSize(12.5).TextColor(pal.faint)
			case tp.detailErr != "":
				a.rrErrorBanner(c, "tv-ep", tp.detailErr, func() { a.tvLoadDetail(tp) })
			default:
				ui.Text(c, "暂无选集").FontSize(12.5).TextColor(pal.faint)
			}
		})
		return
	}
	if len(tp.detail.Routes) > 1 {
		ui.Column(c.Key("tv-routes")).Padding(10, 14, 6, 14).Gap(6).Children(func() {
			ui.Text(c, "线路").FontSize(11.5).FontWeight(600).TextColor(pal.faint)
			ui.Row(c.Key("tv-routes-wrap")).Wrap().Gap(6).Children(func() {
				for i, r := range tp.detail.Routes {
					label := tvFirst(r.Flag, fmt.Sprintf("线路 %d", i+1))
					if a.rrPill(c, fmt.Sprintf("tv-route:%d", i), fmt.Sprintf("%s · %d", label, len(r.Episodes)), i == tp.routeIdx) && i != tp.routeIdx {
						ep := min(max(0, tp.epIdx), max(0, len(r.Episodes)-1))
						a.tvPlayEpisode(i, ep, tp.currentPos())
						tp.epList = ui.ListState{}
					}
				}
			})
		})
	}
	eps := tp.episodes()
	grouped := len(eps) > tvEpisodeGroupMin
	nGroups := 1
	if grouped {
		nGroups = (len(eps) + tvEpisodeGroupSize - 1) / tvEpisodeGroupSize
		tp.epGroup = min(max(0, tp.epGroup), nGroups-1)
		ui.Row(c.Key("tv-ep-groups")).Wrap().Padding(4, 14, 6, 14).Gap(6).Children(func() {
			for g := range nGroups {
				from, to := g*tvEpisodeGroupSize+1, min((g+1)*tvEpisodeGroupSize, len(eps))
				if a.rrPill(c, fmt.Sprintf("tv-epg:%d", g), fmt.Sprintf("%d-%d", from, to), g == tp.epGroup) {
					tp.epGroup = g
					tp.epList = ui.ListState{}
				}
			}
		})
	}
	start, end := 0, len(eps)
	if grouped {
		start = tp.epGroup * tvEpisodeGroupSize
		end = min(start+tvEpisodeGroupSize, len(eps))
	}
	slice := eps[start:end]
	labels := tvEpisodeLabels(eps)
	sliceLabels := labels[start:end]
	cols := tvEpisodeCols(sliceLabels)
	rows := (len(slice) + cols - 1) / cols
	tp.epList.KeepOffset = true
	ui.List(c.Key(fmt.Sprintf("tv-ep-grid:%d:%d:%d", tp.routeIdx, tp.epGroup, cols)), &tp.epList, rows, func(row int) {
		ui.Row(c).Padding(4, 14).Gap(8).AlignItems(ui.Center).Children(func() {
			for j := range cols {
				idx := start + row*cols + j
				if idx >= end {
					ui.Box(c).Grow(1).Basis(0)
					continue
				}
				active := idx == tp.epIdx
				label := labels[idx]
				btn := ui.ButtonBase(c.Key(fmt.Sprintf("tv-ep:%d", idx))).Height(34).PaddingX(6).Radius(8).Grow(1).Basis(0).MinWidth(0).
					Center().FocusRing(false).Label(label)
				switch {
				case active:
					btn.Background(pal.accent.Alpha(0.16)).Border(1, pal.accent.Alpha(0.5))
				case btn.Hovered():
					btn.Background(pal.pillHoverBg).Border(1, pal.cardBorder)
				default:
					btn.Background(pal.pillBg).Border(1, pal.cardBorder)
				}
				btn.Children(func() {
					ui.Text(c, label).FontSize(12.5).FontWeight(onOff(active, 700, 500)).
						TextColor(onOff(active, pal.accent, pal.text)).SingleLine()
				})
				if btn.Clicked() && !active {
					a.tvPlayEpisode(tp.routeIdx, idx, 0)
				}
			}
		})
	}).Grow(1).Padding(4, 0, 12, 0)
}

var (
	tvEpSizePrefixRe = regexp.MustCompile(`^\s*[\[【]\s*\d+(?:\.\d+)?\s*(?:TB|GB|MB|KB|T|G|M|K)\s*[\]】]\s*`)
	tvEpTrailTagRe   = regexp.MustCompile(`\s*【[^】]*】\s*$`)
	tvEpExtRe        = regexp.MustCompile(`(?i)\.(?:mp4|mkv|avi|ts|mov|flv|wmv|rmvb|webm|m4v|iso|mp3|zip)$`)
	tvEpCopySuffixRe = regexp.MustCompile(`\s*[(（]\d+[)）]\s*$`)
	tvEpTechNoiseRe  = regexp.MustCompile(`(?i)(?:^|[.\s_\-])(?:2160p|1080p|720p|480p|4k|8k|uhd|hdr\d*|dv|dolby|web-?dl|webrip|bluray|bdrip|remux|hevc|h\.?26[45]|x26[45]|aac|ac3|eac3|dts|ddp[\d.]*|atmos|flac|10bit|60fps|hq)(?:$|[.\s_\-])`)
	tvEpSeasonEpRe   = regexp.MustCompile(`(?i)(?:^|[.\s_\-\[(])S(\d{1,2})E(\d{1,4})(?:$|[.\s_\-\])])`)
	tvEpShortEpRe    = regexp.MustCompile(`(?i)^(?:EP?|第)\s*(\d{1,4})(?:\s*集)?(?:$|[.\s_\-])`)
	tvEpLeadNumRe    = regexp.MustCompile(`^(\d{1,4})(?:$|[.\s_\-])`)
)

// tvEpisodeLabels builds concise episode button labels: strips netdisk size
// prefixes ("[247.2MB]"), trailing source tags ("【W-无上神帝】"), file
// extensions, and release-filename tech noise, extracts clean episode numbers
// (e.g. "S01E505" -> "E505"), strips shared show-title prefixes, and
// disambiguates duplicate episode labels while preserving real episode titles.
func tvEpisodeLabels(eps []tvbox.Episode) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		raw := tvFirst(strings.TrimSpace(e.Name), fmt.Sprintf("第%d集", i+1))
		out[i] = tvCleanEpisodeRaw(raw)
	}

	// If almost all episodes are release filenames with SxxEyy, extract clean
	// Eyy (single season) or SxxEyy (multi-season) labels.
	if len(out) >= 2 {
		seasons := map[string]bool{}
		seNums := make([][2]string, len(out))
		seHits := 0
		for i, s := range out {
			if m := tvEpSeasonEpRe.FindStringSubmatch(s); m != nil && tvEpTechNoiseRe.MatchString(s) {
				seasons[m[1]] = true
				seNums[i] = [2]string{m[1], m[2]}
				seHits++
			}
		}
		if seHits > 0 && seHits*2 >= len(out) {
			multiSeason := len(seasons) > 1
			for i, se := range seNums {
				if se[1] == "" {
					continue
				}
				if multiSeason {
					out[i] = "S" + se[0] + "E" + se[1]
				} else {
					out[i] = "E" + se[1]
				}
			}
			return tvDisambiguateLabels(out)
		}
	}

	// Strip tech-tag suffixes on release-style names like "01-4K" / "E01-2160p".
	for i, s := range out {
		if tvEpTechNoiseRe.MatchString(s) {
			if m := tvEpShortEpRe.FindStringSubmatch(s); m != nil {
				out[i] = "E" + m[1]
				continue
			}
			if m := tvEpLeadNumRe.FindStringSubmatch(s); m != nil {
				out[i] = m[1]
				continue
			}
		}
	}

	// Strip shared show-title prefix (e.g. "星空下的仁医(粤)01" -> "01").
	if len(out) >= 2 {
		prefix := []rune(out[0])
		for _, s := range out[1:] {
			r := []rune(s)
			n := min(len(prefix), len(r))
			k := 0
			for k < n && prefix[k] == r[k] {
				k++
			}
			prefix = prefix[:k]
			if len(prefix) == 0 {
				break
			}
		}
		for len(prefix) > 0 {
			last := prefix[len(prefix)-1]
			if (last >= '0' && last <= '9') || last == '第' || last == 'E' || last == 'e' {
				prefix = prefix[:len(prefix)-1]
				continue
			}
			break
		}
		if len(prefix) >= 3 {
			pstr := string(prefix)
			trimmed := make([]string, len(out))
			ok := true
			for i, s := range out {
				rest := strings.TrimLeft(strings.TrimPrefix(s, pstr), " -_·:：/.")
				if rest == "" {
					ok = false
					break
				}
				trimmed[i] = rest
			}
			if ok {
				out = trimmed
			}
		}
	}

	return tvDisambiguateLabels(out)
}

func tvCleanEpisodeRaw(raw string) string {
	s := strings.TrimSpace(raw)
	s = tvEpSizePrefixRe.ReplaceAllString(s, "")
	s = tvEpTrailTagRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	hadExt := tvEpExtRe.MatchString(s)
	s = tvEpExtRe.ReplaceAllString(s, "")
	if hadExt {
		s = tvEpCopySuffixRe.ReplaceAllString(s, "")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return raw
	}
	return s
}

func tvDisambiguateLabels(labels []string) []string {
	totals := make(map[string]int, len(labels))
	for _, s := range labels {
		totals[s]++
	}
	seen := make(map[string]int, len(labels))
	for i, s := range labels {
		if totals[s] <= 1 {
			continue
		}
		seen[s]++
		if seen[s] > 1 {
			labels[i] = fmt.Sprintf("%s·%d", s, seen[s])
		}
	}
	return labels
}

func tvEpisodeCols(labels []string) int {
	maxLen := 0
	for _, s := range labels {
		if n := len([]rune(s)); n > maxLen {
			maxLen = n
		}
	}
	switch {
	case maxLen <= 5:
		return 5
	case maxLen <= 10:
		return 3
	case maxLen <= 18:
		return 2
	default:
		return 1
	}
}

func tvShortEpisodeNames(eps []tvbox.Episode) bool {
	for _, e := range eps {
		if len([]rune(e.Name)) > 5 {
			return false
		}
	}
	return true
}

func (a *app) tvDetailBody(c *ui.Context, t *tvApp, tp *tvPlayer) {
	v := tp.vod
	ui.Scroll(c.Key("tv-detail-scroll")).Grow(1).TrackScroll(&tp.detailScroll).Padding(14, 16, 20, 16).Gap(12).Children(func() {
		ui.Row(c).Gap(14).AlignItems(ui.Start).Children(func() {
			ui.Box(c).Width(104).AspectRatio(2.0 / 3.0).Radius(8).Clip().Background(pal.well).Shrink(0).Children(func() {
				if t.img != nil && v.CoverURL != "" {
					if bmp := t.img.getSized(v.CoverURL, coverEdge); bmp != nil {
						ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
					}
				}
			})
			ui.Column(c).Gap(8).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				ui.Text(c, tp.title()).FontSize(16).FontWeight(700).TextColor(pal.strong).MaxLines(3)
				ui.Row(c).Wrap().Gap(6).Children(func() {
					for _, tag := range []string{v.Year, v.Area, v.TypeName, v.Lang, v.Remarks} {
						if s := strings.TrimSpace(tag); s != "" {
							tvTag(c, s, pal.muted)
						}
					}
					if rrHasScore(v.Score) {
						tvTag(c, "★ "+v.Score, ui.Hex("#f5b82e"))
					}
				})
			})
		})
		tvDetailLine(c, "导演", v.Director)
		tvDetailLine(c, "主演", v.Actor)
		if s := strings.TrimSpace(v.Content); s != "" {
			ui.Text(c, "简介").FontSize(12).FontWeight(600).TextColor(pal.faint)
			ui.Text(c, s).FontSize(13).LineHeight(1.55).TextColor(pal.text)
		}
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
		info := tp.sourceLabel()
		if tp.res != nil {
			info = tvJoin(info, tp.res.Format, onOff(tp.res.Parse, "解析线路", ""), onOff(len(tp.res.Headers) > 0, "带请求头", ""))
		}
		tvDetailLine(c, "来源", info)
	})
}

func tvDetailLine(c *ui.Context, k, v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	ui.Row(c).Gap(10).AlignItems(ui.Start).Children(func() {
		ui.Text(c, k).FontSize(12).FontWeight(600).TextColor(pal.faint).Width(34).Shrink(0)
		ui.Text(c, v).FontSize(12.5).TextColor(pal.text).MaxLines(4).Grow(1).Shrink(1).MinWidth(0)
	})
}

func tvTag(c *ui.Context, s string, color ui.Color) {
	ui.Row(c).Height(22).PaddingX(8).Radius(6).AlignItems(ui.Center).Background(pal.pillBg).Border(1, pal.pillBorder).Children(func() {
		ui.Text(c, s).FontSize(11.5).FontWeight(500).TextColor(color).SingleLine().MaxWidth(260)
	})
}

// tvLiveDrawerBody lists the live groups and channels beside the live player.
func (a *app) tvLiveDrawerBody(c *ui.Context, t *tvApp, tp *tvPlayer) {
	if len(t.liveGroups) > 1 {
		ui.ScrollHorizontal(c.Key("tv-live-dgroups")).Height(30+barGutter).Padding(10, 14, barGutter, 14).Gap(6).AlignItems(ui.Center).Children(func() {
			for i, g := range t.liveGroups {
				if a.rrPill(c, fmt.Sprintf("tv-ldg:%d", i), g.Name, i == t.liveGroupIdx && t.liveFilter == "") {
					t.liveGroupIdx, t.liveFilter = i, ""
					tp.liveList = ui.ListState{}
				}
			}
		})
	}
	chs := t.liveChannels()
	ui.List(c.Key(fmt.Sprintf("tv-live-dlist:%d", t.liveGroupIdx)), &tp.liveList, len(chs), func(i int) {
		ch := chs[i]
		active := ch.Name == tp.channel.Name && ch.Group == tp.channel.Group
		row := ui.ButtonBase(c.Key(fmt.Sprintf("tv-ldch:%d:%s", i, ch.Name))).Row().Height(40).Margin(2, 10).PaddingX(12).Gap(10).Radius(8).
			AlignItems(ui.Center).FocusRing(false).Label(ch.Name)
		switch {
		case active:
			row.Background(pal.accent.Alpha(0.14))
		case row.Hovered():
			row.Background(pal.hover)
		}
		row.Children(func() {
			ui.Icon(c, iconLive).Size(14, 14).TextColor(onOff(active, pal.accent, pal.faint))
			ui.Text(c, ch.Name).FontSize(13).FontWeight(onOff(active, 700, 500)).TextColor(onOff(active, pal.accent, pal.text)).SingleLine().Grow(1).Shrink(1).MinWidth(0)
			if len(ch.URLs) > 1 {
				ui.Text(c, fmt.Sprintf("%d 线", len(ch.URLs))).FontSize(11).TextColor(pal.faint).SingleLine()
			}
		})
		if row.Clicked() && !active {
			a.tvOpenLive(ch)
		}
	}).Grow(1).Padding(6, 0, 10, 0)
}

// tvPrimaryButton is a filled accent button.
func tvPrimaryButton(c *ui.Context, key, label string, h float32) bool {
	b := ui.ButtonBase(c.Key(key)).Height(h).PaddingX(14).Radius(h / 2).Center().FocusRing(false).Label(label)
	b.Background(onOff(b.Hovered(), pal.accent.Alpha(0.86), pal.accent)).Children(func() {
		ui.Text(c, label).FontSize(12.5).FontWeight(600).TextColor(white).SingleLine()
	})
	return b.Clicked()
}
