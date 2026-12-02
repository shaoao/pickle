package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/bili"
	"douyin/internal/hub"
	"douyin/internal/media"
	"douyin/internal/yt"
)

const (
	ytDrawerTabComments  = 0
	ytDrawerTabChapters  = 1
	ytDrawerTabRelated   = 2
	ytHoverPrefetchDelay = 180 * time.Millisecond
	ytPrefetchTTL        = 60 * time.Second
	ytPrefetchMaxEntries = 4
)

type ytPrefetchEntry struct {
	done    chan struct{}
	ws      *yt.WatchSession
	err     error
	readyAt time.Time
}

type ytWatchPrefetch struct {
	// UI-thread only.
	hoverID    string
	hoverSince time.Time
	lastSeenAt time.Time
	activeID   string
	activeStop context.CancelFunc

	mu      sync.Mutex
	entries map[string]*ytPrefetchEntry
	order   []string
}

func (p *ytWatchPrefetch) removeOrderLocked(videoID string) {
	for i, id := range p.order {
		if id == videoID {
			p.order = append(p.order[:i], p.order[i+1:]...)
			return
		}
	}
}

func (p *ytWatchPrefetch) close() {
	if p.activeStop != nil {
		p.activeStop()
		p.activeStop = nil
	}
	p.hoverID = ""
	p.activeID = ""
	p.mu.Lock()
	clear(p.entries)
	p.order = nil
	p.mu.Unlock()
}

func (p *ytWatchPrefetch) hasFresh(videoID string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[videoID]
	if !ok {
		return false
	}
	select {
	case <-e.done:
		return e.err == nil && e.ws != nil && now.Sub(e.readyAt) < ytPrefetchTTL
	default:
		return true
	}
}

func (p *ytWatchPrefetch) putInFlight(videoID string) *ytPrefetchEntry {
	e := &ytPrefetchEntry{done: make(chan struct{})}
	p.mu.Lock()
	if p.entries == nil {
		p.entries = make(map[string]*ytPrefetchEntry, ytPrefetchMaxEntries)
	}
	if _, exists := p.entries[videoID]; !exists {
		if len(p.order) >= ytPrefetchMaxEntries {
			evict := p.order[0]
			p.order = p.order[1:]
			delete(p.entries, evict)
		}
		p.order = append(p.order, videoID)
	}
	p.entries[videoID] = e
	p.mu.Unlock()
	return e
}

func (p *ytWatchPrefetch) deleteIf(videoID string, target *ytPrefetchEntry) {
	p.mu.Lock()
	if p.entries[videoID] == target {
		delete(p.entries, videoID)
		p.removeOrderLocked(videoID)
	}
	p.mu.Unlock()
}

// Consumes the entry so retries always fetch fresh state.
func (p *ytWatchPrefetch) take(ctx context.Context, videoID string) (*yt.WatchSession, bool) {
	p.mu.Lock()
	e, ok := p.entries[videoID]
	if ok {
		delete(p.entries, videoID)
		p.removeOrderLocked(videoID)
	}
	p.mu.Unlock()
	if !ok || e == nil {
		return nil, false
	}
	select {
	case <-e.done:
	case <-ctx.Done():
		return nil, false
	}
	if e.err != nil || e.ws == nil || time.Since(e.readyAt) >= ytPrefetchTTL {
		return nil, false
	}
	return e.ws, true
}

func ytPreconnectMedia(ctx context.Context, svc yt.Service, rawURL string) {
	if svc == nil || rawURL == "" {
		return
	}
	client := svc.MediaClient()
	if client == nil {
		return
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, u.Scheme+"://"+u.Host+"/generate_204", nil)
	if err != nil {
		return
	}
	for k, v := range svc.MediaHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
}

func (a *app) ytNoteCardHover(c *ui.Context, v yt.Video) {
	y := a.yt
	if y == nil || y.svc == nil || v.ID == "" || v.IsLive || !y.svc.FastWatchReady() {
		return
	}
	if y.player != nil && y.player.video.ID == v.ID {
		return
	}
	now := c.Now()
	p := &y.prefetch
	if p.hoverID != v.ID || now.Sub(p.lastSeenAt) > ytHoverPrefetchDelay+120*time.Millisecond {
		p.hoverID = v.ID
		p.hoverSince = now
	}
	p.lastSeenAt = now
	elapsed := now.Sub(p.hoverSince)
	if elapsed < ytHoverPrefetchDelay {
		c.After(ytHoverPrefetchDelay - elapsed)
		return
	}
	if p.hasFresh(v.ID, now) {
		return
	}
	if p.activeStop != nil && p.activeID != v.ID {
		p.activeStop()
		p.activeStop = nil
	}
	pctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	p.activeID = v.ID
	p.activeStop = cancel
	entry := p.putInFlight(v.ID)
	svc := y.svc
	vid := v.ID
	go func() {
		ws, err := svc.Watch(pctx, vid)
		if err != nil || ws == nil || ws.PlayabilityErr != "" {
			entry.err = err
			if err == nil {
				entry.err = errors.New("unplayable")
			}
			close(entry.done)
			p.deleteIf(vid, entry)
			cancel()
			return
		}
		entry.ws = ws
		entry.readyAt = time.Now()
		close(entry.done)
		if ws.ServerABRURL != "" {
			ytPreconnectMedia(pctx, svc, ws.ServerABRURL)
		}
		cancel()
	}()
}

type ytReplyThread struct {
	open    bool
	items   []yt.Comment
	seen    map[string]bool
	cont    string
	hasMore bool
	loaded  bool
	loading bool
	err     string
	gen     int
}

type ytCommentFeed struct {
	token   string
	items   []yt.Comment
	seen    map[string]bool
	total   string
	cont    string
	hasMore bool
	loaded  bool
	loading bool
	err     string
	gen     int
	threads map[string]*ytReplyThread
	list    ui.ListState
}

func newYTCommentFeed() *ytCommentFeed {
	return &ytCommentFeed{
		seen:    map[string]bool{},
		threads: map[string]*ytReplyThread{},
	}
}

func (f *ytCommentFeed) appendUnique(items []yt.Comment) int {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	added := 0
	for _, it := range items {
		if it.ID != "" {
			if f.seen[it.ID] {
				continue
			}
			f.seen[it.ID] = true
		}
		f.items = append(f.items, it)
		added++
	}
	return added
}

type ytPlayer struct {
	video   yt.Video
	session *yt.WatchSession
	detail  yt.VideoDetail

	wantHeight int // 0 = auto
	curHeight  int
	curFPS     int
	heights    []int

	pl       players
	loading  bool
	status   string
	cancel   context.CancelFunc
	loadGen  int
	errMsg   string
	signIn   bool // the error is YouTube wanting a sign-in
	paused   bool
	resume   time.Duration
	lastAt   time.Duration
	seekTo   time.Duration
	seeking  bool
	seekWait seekWait
	finished bool
	dragging bool
	dragAt   float32

	hud          hgStageHUD
	qualityOpen  bool
	speedOpen    bool
	volumeOpen   bool
	subtitleOpen bool

	drawerOpen  bool
	drawerInit  bool
	drawerTab   int
	descOpen    bool
	belowScroll ui.ScrollState

	// Subtitles (original + Chinese translation)
	subtitles    []yt.SubtitleTrack
	activeSubIdx int
	subCues      []yt.SubtitleCue
	subBilingual bool
	subLoading   bool
	subGen       int

	// Interactions
	likeBusy  bool
	subBusy   bool
	laterBusy bool

	// Comments & related
	comments    *ytCommentFeed
	relatedList ui.ListState
	chapList    ui.ListState
}

func (yp *ytPlayer) stageKey() string {
	if yp == nil {
		return ""
	}
	return yp.video.ID
}

func (yp *ytPlayer) duration() time.Duration {
	if yp == nil {
		return 0
	}
	if yp.pl.vp != nil {
		if sp, ok := yp.pl.vp.(*streamPlayer); ok && sp.engine != nil && sp.engine.Duration() > 0 {
			return sp.engine.Duration()
		}
		if cp, ok := yp.pl.vp.(hgClockPlayer); ok && cp.Duration() > 0 {
			return cp.Duration()
		}
	}
	if yp.detail.DurationSec > 0 {
		return time.Duration(yp.detail.DurationSec) * time.Second
	}
	if yp.video.DurationSec > 0 {
		return time.Duration(yp.video.DurationSec) * time.Second
	}
	return 0
}

func (yp *ytPlayer) at() time.Duration {
	if yp == nil {
		return 0
	}
	if yp.pl.vp != nil {
		if yp.pl.live != nil {
			if sp, ok := yp.pl.vp.(*streamPlayer); ok {
				sp.update()
			}
			pos := yp.pl.live.Position()
			if yp.seeking {
				if !yp.pl.live.Seeking() && (pos-yp.seekTo).Abs() < 2*time.Second {
					yp.seeking = false
				} else {
					return yp.seekTo
				}
			}
			if pos > 0 {
				return pos
			}
		} else if cp, ok := yp.pl.vp.(hgClockPlayer); ok {
			if pos := cp.Position(); pos > 0 {
				return pos
			}
		}
	}
	return yp.resume
}

func (yp *ytPlayer) releasePlayer() {
	if yp == nil {
		return
	}
	if yp.cancel != nil {
		yp.cancel()
		yp.cancel = nil
	}
	yp.pl.close()
	yp.pl = players{}
	yp.loading = false
	yp.seeking = false
}

func (yp *ytPlayer) applyVolume(gain float64, muted bool) {
	if yp == nil {
		return
	}
	if yp.pl.live != nil {
		yp.pl.live.SetMuted(muted)
		yp.pl.live.SetLoudnessNorm(loudnessNormNow.Load())
		yp.pl.live.SetVolume(gain)
	}
	if cp, ok := yp.pl.vp.(hgClockPlayer); ok {
		cp.SetMuted(muted)
		cp.SetVolume(gain)
	}
}

func (yp *ytPlayer) applySpeed(speed float64) {
	if yp == nil || speed <= 0 {
		return
	}
	if yp.pl.live != nil {
		yp.pl.live.SetSpeed(speed)
	}
	if cp, ok := yp.pl.vp.(hgClockPlayer); ok {
		cp.SetSpeed(speed)
	}
}

func (yp *ytPlayer) playMedia(gain float64, muted bool) {
	if yp == nil || yp.pl.vp == nil {
		return
	}
	yp.pl.vp.Play()
	yp.applyVolume(gain, muted)
	if yp.pl.live != nil {
		yp.pl.live.Play()
	}
}

func (yp *ytPlayer) pauseMedia() {
	if yp == nil || yp.pl.vp == nil {
		return
	}
	yp.pl.vp.Pause()
	if yp.pl.live != nil {
		yp.pl.live.Pause()
	}
}

// jump is a seek the user asked for: the stage shows when it waits for data.
func (yp *ytPlayer) jump(t time.Duration) {
	yp.seekMedia(t)
	yp.seekWait.start()
}

func (yp *ytPlayer) seekMedia(t time.Duration) {
	if yp == nil {
		return
	}
	if yp.pl.live != nil {
		yp.pl.live.Seek(t)
	}
	if cp, ok := yp.pl.vp.(hgClockPlayer); ok {
		cp.Seek(t)
	}
	yp.seekTo = t
	yp.seeking = true
	yp.lastAt = t
	yp.resume = t
	yp.finished = false
}

func (a *app) ytPlaying() bool {
	if a.mode != modeYouTube || a.yt == nil {
		return false
	}
	top := a.yt.top()
	return top != nil && top.kind == ytPagePlayer
}

func (a *app) ytApplyVolume(gain float64, muted bool) {
	if a.yt != nil && a.yt.player != nil {
		a.yt.player.applyVolume(gain, muted)
	}
}

func (a *app) ytApplySpeed(speed float64) {
	if a.yt != nil && a.yt.player != nil {
		a.yt.player.applySpeed(speed)
	}
}

func (a *app) ytStopPlayer() {
	a.ytCheckpoint()
	if a.yt != nil && a.yt.player != nil {
		a.yt.player.releasePlayer()
		a.yt.player = nil
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
}

// ytCheckpoint puts the video playing, at where it is, on the cross-mode
// timeline. The stop paths and a pause call it.
func (a *app) ytCheckpoint() {
	y := a.yt
	if y == nil || y.player == nil {
		return
	}
	yp := y.player
	if yp.video.ID == "" || yp.pl.vp == nil {
		return
	}
	pos := yp.at()
	if pos <= 0 {
		return
	}
	a.recordItem(hub.Item{
		Source: hub.YouTube, ID: yp.video.ID, Title: yp.video.Title,
		Author: yp.video.Author, Cover: yp.video.Cover,
		Duration: yp.duration(), Progress: pos,
	})
}

func (a *app) ytTogglePlay() {
	if a.yt == nil || a.yt.player == nil || a.yt.player.pl.vp == nil {
		return
	}
	yp := a.yt.player
	if yp.paused {
		if yp.finished {
			yp.jump(0)
		}
		yp.paused = false
		yp.playMedia(a.loudness(), a.muted)
	} else {
		yp.paused = true
		yp.pauseMedia()
		a.ytCheckpoint()
	}
}

func (a *app) ytSeekRelative(delta time.Duration) {
	if a.yt == nil || a.yt.player == nil || a.yt.player.pl.vp == nil {
		return
	}
	yp := a.yt.player
	dur := yp.duration()
	target := max(0, yp.at()+delta)
	if dur > 0 && target > dur {
		target = dur
	}
	yp.jump(target)
}

func (a *app) ytOpenVideo(v yt.Video) {
	a.ytOpenVideoAt(v, 0)
}

// ytOpenVideoAt opens v at resume, as the hub's history does.
func (a *app) ytOpenVideoAt(v yt.Video, resume time.Duration) {
	if strings.TrimSpace(v.ID) == "" {
		return
	}
	y := a.ensureYT()
	if y == nil {
		return
	}
	a.ytStopPlayer()

	yp := &ytPlayer{
		video:        v,
		detail:       yt.VideoDetail{Video: v},
		drawerTab:    ytDrawerTabRelated,
		activeSubIdx: -1,
		subBilingual: true,
		comments:     newYTCommentFeed(),
	}
	p := &ytPage{
		kind:  ytPagePlayer,
		title: ytFirstNonEmpty(v.Title, v.ID),
		video: v,
	}
	if top := y.top(); top != nil && top.kind == ytPagePlayer {
		y.stack[len(y.stack)-1] = p
	} else {
		y.stack = append(y.stack, p)
	}
	y.player = yp
	a.ytLoadWatchAndPlay(yp, resume)
}

func (a *app) ytLoadWatchAndPlay(yp *ytPlayer, resume time.Duration) {
	y := a.yt
	if y == nil || y.svc == nil || yp == nil || yp.video.ID == "" {
		return
	}
	yp.releasePlayer()
	ctx, cancel := context.WithCancel(context.Background())
	yp.cancel = cancel
	yp.loading = true
	yp.status = "正在获取视频信息…"
	yp.loadGen++
	yp.errMsg = ""
	yp.signIn = false
	yp.resume = max(0, resume)

	gen := yp.loadGen
	videoID := yp.video.ID
	wantH := yp.wantHeight
	svc := y.svc
	allowAV1 := y.cfg.AllowAV1
	preferH264 := y.cfg.PreferH264 || !allowAV1
	native := a.win != nil && media.NativeAvailable
	openFn := a.openYTStream
	if openFn == nil {
		if native && resume == 0 {
			openFn = a.openYTStreamNativeImmediate
		} else {
			openFn = a.openHGStreamDefault
		}
	}
	prepFn := a.prepareYTSABR
	if prepFn == nil {
		a.ytWeb.a = a
		a.ytWeb.open() // robots.txt loads while the watch page downloads
		prepFn = func(c context.Context, s yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return a.ytWeb.PrepareSABR(c, s, ws)
		}
	}

	go func() {
		start := time.Now()
		var watched, signed time.Duration
		var ws *yt.WatchSession
		var err error
		if cached, ok := y.prefetch.take(ctx, videoID); ok {
			ws = cached
		} else {
			wctx, wcancel := context.WithTimeout(ctx, ytRequestTimeout)
			ws, err = svc.Watch(wctx, videoID)
			wcancel()
		}
		watched = time.Since(start)
		if err != nil {
			a.post(func() {
				if a.yt != y || y.player != yp || yp.loadGen != gen {
					return
				}
				yp.loading = false
				yp.errMsg = "载入失败：" + err.Error()
			})
			return
		}

		// Publish detail, chapters, related videos, and subtitle list immediately while stream prepares.
		a.post(func() {
			if a.yt != y || y.player != yp || yp.loadGen != gen {
				return
			}
			yp.session = ws
			yp.detail = ws.Detail
			if ws.Detail.Title != "" {
				yp.video.Title = ws.Detail.Title
				if top := y.top(); top != nil && top.kind == ytPagePlayer {
					top.title = ws.Detail.Title
				}
			}
			if ws.Detail.Author != "" {
				yp.video.Author = ws.Detail.Author
				yp.video.ChannelID = ws.Detail.ChannelID
				yp.video.AuthorAvatar = ws.Detail.AuthorAvatar
			}
			if ws.Detail.DurationSec > 0 {
				yp.video.DurationSec = ws.Detail.DurationSec
				yp.video.DurationText = ws.Detail.DurationText
			}
			yp.heights = yt.AvailableHeights(ws.Formats, allowAV1)
			yp.subtitles = ws.Subtitles
			yp.status = "正在准备原生播放流…"
			if ws.Detail.CommentsToken != "" {
				yp.comments.token = ws.Detail.CommentsToken
				a.ytLoadComments(yp, true)
			}
			if !a.subtitlesOff && len(ws.Subtitles) > 0 && yp.activeSubIdx < 0 {
				idx := pickYTSubtitleTrack(ws.Subtitles)
				if idx >= 0 {
					a.ytSelectSubtitle(yp, idx)
				}
			}
		})

		if ws.DetailPending || ws.AccountPending {
			needPage := ws.DetailPending
			needAccount := ws.AccountPending
			chID := ws.Detail.ChannelID
			go func() {
				dctx, dcancel := context.WithTimeout(ctx, ytRequestTimeout)
				det, derr := svc.WatchDetail(dctx, videoID, chID, needPage)
				dcancel()
				if derr != nil {
					return
				}
				a.post(func() {
					if a.yt != y || y.player != yp || yp.loadGen != gen {
						return
					}
					mergeYTWatchDetail(yp, det, needAccount)
					if yp.detail.CommentsToken != "" && yp.comments.token == "" {
						yp.comments.token = yp.detail.CommentsToken
						a.ytLoadComments(yp, true)
					}
				})
			}()
		}

		if ws.PlayabilityErr != "" {
			a.post(func() {
				if a.yt != y || y.player != yp || yp.loadGen != gen {
					return
				}
				yp.loading = false
				yp.errMsg = "YouTube 提示：" + ws.PlayabilityErr
				yp.signIn = ws.NeedSignIn
			})
			return
		}

		var (
			pl     players
			selH   int
			selFPS int
		)
		if ws.IsLive && ws.HLSManifestURL != "" {
			opts := media.StreamOptions{
				Headers: svc.MediaHeaders(),
				Client:  svc.MediaClient(),
			}
			pl, err = openFn(ctx, ws.HLSManifestURL, opts, native)
		} else {
			if ws.ServerABRURL == "" || len(ws.UstreamerConfig) == 0 {
				err = fmt.Errorf("未获取到 SABR 播放流（可能是受 DRM 保护或受限视频，可点击「浏览器打开」）")
			} else {
				vFmt, aFmt := yt.PickFormats(ws.Formats, wantH, preferH264, allowAV1)
				if vFmt == nil {
					err = fmt.Errorf("未找到可硬件解码的视频轨")
				} else {
					selH, selFPS = vFmt.Res(), vFmt.FPS
					if a.prepareYTSABR == nil && !a.ytWeb.isWarm(ws.PlayerJSURL) {
						go ytPreconnectMedia(ctx, svc, ws.ServerABRURL)
					}
					var solvedURL string
					var poToken []byte
					solvedURL, poToken, err = prepFn(ctx, svc, ws)
					signed = time.Since(start) - watched
					if err == nil {
						var jsMu sync.Mutex
						curJSURL := ws.PlayerJSURL
						sabrSrc := &media.SABRSource{
							VideoID:         ws.VideoID,
							StreamingURL:    solvedURL,
							UstreamerConfig: ws.UstreamerConfig,
							PoToken:         poToken,
							ClientNameID:    1,
							ClientVersion:   ws.ClientVersion,
							Video:           ytFormatToSABR(*vFmt),
							Duration:        time.Duration(ws.Detail.DurationSec) * time.Second,
							Live:            ws.IsLive,
							OnMintPo: func(mctx context.Context) ([]byte, error) {
								a.ytWeb.a = a
								return a.ytWeb.MintPoToken(mctx, svc, ws.VideoID)
							},
							OnBackoff: func(wait time.Duration) {
								secs := max(1, int(math.Ceil(wait.Seconds())))
								a.post(func() {
									if a.yt != y || y.player != yp || yp.loadGen != gen {
										return
									}
									yp.status = fmt.Sprintf("YouTube 前贴片等待（约 %d 秒）…", secs)
								})
							},
							OnSolveN: func(sctx context.Context, origN string) (string, error) {
								jsMu.Lock()
								jsURL := curJSURL
								jsMu.Unlock()
								if jsURL == "" {
									return origN, nil
								}
								a.ytWeb.a = a
								return a.ytWeb.SolveN(sctx, svc, jsURL, origN)
							},
							OnReload: func(rctx context.Context, _ string) (media.SABRReloadResult, error) {
								nws, rerr := svc.Watch(rctx, ws.VideoID)
								if rerr != nil {
									return media.SABRReloadResult{}, rerr
								}
								nu, np, perr := prepFn(rctx, svc, nws)
								if perr != nil {
									return media.SABRReloadResult{}, perr
								}
								if nws.PlayerJSURL != "" {
									jsMu.Lock()
									curJSURL = nws.PlayerJSURL
									jsMu.Unlock()
								}
								return media.SABRReloadResult{
									StreamingURL:    nu,
									UstreamerConfig: nws.UstreamerConfig,
									PoToken:         np,
								}, nil
							},
						}
						if aFmt != nil {
							at := ytFormatToSABR(*aFmt)
							sabrSrc.Audio = &at
						}
						opts := media.StreamOptions{
							Headers: svc.MediaHeaders(),
							Client:  svc.MediaClient(),
							SABR:    sabrSrc,
						}
						pl, err = openFn(ctx, "", opts, native)
						if errors.Is(err, media.ErrSABRLiveUnsupported) {
							err = errors.New("Windows 版暂不支持播放 YouTube 直播，可点击「浏览器打开」观看")
						}
					}
				}
			}
		}

		log.Printf("youtube: %s opened in %v: watch %v, sign %v, stream %v, err %v", videoID,
			time.Since(start).Round(time.Millisecond), watched.Round(time.Millisecond), signed.Round(time.Millisecond),
			(time.Since(start) - watched - signed).Round(time.Millisecond), err)
		a.post(func() {
			if a.yt != y || y.player != yp || yp.loadGen != gen || ctx.Err() != nil {
				pl.close()
				cancel()
				return
			}
			yp.loading = false
			yp.cancel = nil
			cancel()
			if err != nil {
				pl.close()
				yp.errMsg = err.Error()
				return
			}
			yp.pl = pl
			yp.curHeight = selH
			yp.curFPS = selFPS
			yp.errMsg = ""
			yp.finished = false
			speed := a.speed
			if speed <= 0 {
				speed = 1
			}
			yp.applySpeed(speed)
			if resume > 0 {
				yp.seekMedia(resume)
			}
			volumeNow.Store(a.loudness())
			yp.paused = false
			yp.playMedia(a.loudness(), a.muted)
		})
	}()
}

func (a *app) openYTStreamNativeImmediate(ctx context.Context, rawURL string, opts media.StreamOptions, _ bool) (players, error) {
	live, err := media.OpenNativeWithOptions(ctx, rawURL, opts, true)
	if err != nil {
		return players{}, err
	}
	if ctx.Err() != nil {
		live.Close()
		return players{}, ctx.Err()
	}
	var w, h int
	if opts.SABR != nil {
		w, h = opts.SABR.Video.Width, opts.SABR.Video.Height
	}
	return players{
		live: live,
		vp:   &streamPlayer{live: live, native: true, width: w, height: h},
	}, nil
}

func mergeYTWatchDetail(yp *ytPlayer, det yt.VideoDetail, applyAccount bool) {
	if det.Title != "" && yp.detail.Title == "" {
		yp.detail.Title = det.Title
		yp.video.Title = det.Title
	}
	if det.Author != "" {
		yp.detail.Author = det.Author
		yp.video.Author = det.Author
	}
	if det.ChannelID != "" {
		yp.detail.ChannelID = det.ChannelID
		yp.video.ChannelID = det.ChannelID
	}
	if det.AuthorAvatar != "" {
		yp.detail.AuthorAvatar = det.AuthorAvatar
		yp.video.AuthorAvatar = det.AuthorAvatar
	}
	if det.SubCountText != "" {
		yp.detail.SubCountText = det.SubCountText
	}
	if det.ViewText != "" {
		yp.detail.ViewText = det.ViewText
		yp.video.ViewText = det.ViewText
	}
	if det.PublishText != "" {
		yp.detail.PublishText = det.PublishText
		yp.video.PublishText = det.PublishText
	}
	if det.LikesText != "" {
		yp.detail.LikesText = det.LikesText
	}
	if det.FullDescription != "" {
		yp.detail.FullDescription = det.FullDescription
	}
	if len(det.Chapters) > 0 {
		yp.detail.Chapters = det.Chapters
	}
	if len(det.Related) > 0 {
		yp.detail.Related = det.Related
	}
	if det.CommentsToken != "" {
		yp.detail.CommentsToken = det.CommentsToken
	}
	if applyAccount {
		yp.detail.Liked = det.Liked
		yp.detail.Subscribed = det.Subscribed
	}
}

func ytFormatToSABR(f yt.Format) media.SABRTrack {
	return media.SABRTrack{
		Itag:          f.Itag,
		LastModified:  f.LastModified,
		Xtags:         f.Xtags,
		MimeType:      f.MimeType,
		Codecs:        f.Codecs,
		Width:         f.Width,
		Height:        f.Height,
		FPS:           f.FPS,
		Bitrate:       f.Bitrate,
		AudioChannels: f.AudioChannels,
		AudioTrackID:  f.AudioTrackID,
		IsHDR:         f.IsHDR,
		IsDRC:         f.IsDRC,
	}
}

func pickYTSubtitleTrack(tracks []yt.SubtitleTrack) int {
	if len(tracks) == 0 {
		return -1
	}
	// 1. Prefer official Chinese human captions.
	for i, tr := range tracks {
		if !tr.Auto && isChineseSubtitleLang(tr.Lang) {
			return i
		}
	}
	// 2. Prefer English human captions (cleanest to auto-translate).
	for i, tr := range tracks {
		if !tr.Auto && strings.HasPrefix(strings.ToLower(tr.Lang), "en") {
			return i
		}
	}
	// 3. Any human caption track.
	for i, tr := range tracks {
		if !tr.Auto {
			return i
		}
	}
	// 4. First auto-generated track.
	return 0
}

func (a *app) ytSelectSubtitle(yp *ytPlayer, idx int) {
	y := a.yt
	if y == nil || y.svc == nil || yp == nil {
		return
	}
	yp.subtitleOpen = false
	if idx < 0 || idx >= len(yp.subtitles) {
		yp.activeSubIdx = -1
		yp.subCues = nil
		yp.subLoading = false
		yp.subGen++
		return
	}
	yp.activeSubIdx = idx
	yp.subCues = nil
	yp.subLoading = true
	yp.subGen++
	gen := yp.subGen
	tr := yp.subtitles[idx]
	svc := y.svc
	wantTrans := !a.subTranslateOff && !isChineseSubtitleLang(tr.Lang)
	targetLang := a.subtitleTranslateTarget()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cues, err := svc.FetchSubtitles(ctx, tr)
		cancel()
		a.post(func() {
			if a.yt != y || y.player != yp || yp.subGen != gen {
				return
			}
			yp.subLoading = false
			if err != nil {
				return
			}
			yp.subCues = cues
		})
		if err != nil || !wantTrans || len(cues) == 0 {
			return
		}
		tctx, tcancel := context.WithTimeout(context.Background(), 45*time.Second)
		translated, terr := svc.TranslateSubtitles(tctx, cues, targetLang)
		tcancel()
		if terr != nil {
			return
		}
		a.post(func() {
			if a.yt != y || y.player != yp || yp.subGen != gen {
				return
			}
			yp.subCues = translated
		})
	}()
}

func (a *app) ytLoadComments(yp *ytPlayer, reset bool) {
	y := a.yt
	if y == nil || y.svc == nil || yp == nil || yp.comments == nil {
		return
	}
	cf := yp.comments
	tok := cf.cont
	if reset {
		tok = cf.token
		cf.gen++
		cf.items = nil
		cf.seen = map[string]bool{}
		cf.cont = ""
		cf.hasMore = true
		cf.err = ""
	}
	if tok == "" || cf.loading {
		return
	}
	cf.loading = true
	gen := cf.gen
	svc := y.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), ytRequestTimeout)
		page, err := svc.Comments(ctx, tok)
		cancel()
		a.post(func() {
			if a.yt != y || y.player != yp || cf.gen != gen {
				return
			}
			cf.loading = false
			cf.loaded = true
			if err != nil {
				cf.err = err.Error()
				return
			}
			if page.TotalText != "" {
				cf.total = page.TotalText
			}
			added := cf.appendUnique(page.Items)
			cf.cont = page.Continuation
			cf.hasMore = page.HasMore && page.Continuation != "" && added > 0
		})
	}()
}

func (a *app) ytToggleReplies(yp *ytPlayer, cm yt.Comment) {
	if yp == nil || yp.comments == nil || cm.ReplyToken == "" {
		return
	}
	th := yp.comments.threads[cm.ID]
	if th == nil {
		th = &ytReplyThread{seen: map[string]bool{}, cont: cm.ReplyToken, hasMore: true}
		yp.comments.threads[cm.ID] = th
	}
	th.open = !th.open
	if th.open && !th.loaded {
		a.ytLoadReplies(yp, th)
	}
}

// ytLoadReplies loads th's next page of replies.
func (a *app) ytLoadReplies(yp *ytPlayer, th *ytReplyThread) {
	y := a.yt
	if y == nil || y.svc == nil || th.loading || th.cont == "" {
		return
	}
	th.loading = true
	th.err = ""
	th.gen++
	gen := th.gen
	tok := th.cont
	svc := y.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), ytRequestTimeout)
		page, err := svc.Comments(ctx, tok)
		cancel()
		a.post(func() {
			if a.yt != y || y.player != yp || th.gen != gen {
				return
			}
			th.loading = false
			th.loaded = true
			if err != nil {
				th.err = err.Error()
				return
			}
			for _, it := range page.Items {
				if !th.seen[it.ID] {
					th.seen[it.ID] = true
					th.items = append(th.items, it)
				}
			}
			th.cont = page.Continuation
			th.hasMore = page.HasMore && page.Continuation != ""
		})
	}()
}

func (a *app) ytToggleLike(yp *ytPlayer) {
	y := a.yt
	if y == nil || y.svc == nil || yp == nil || yp.likeBusy {
		return
	}
	if !y.signedIn {
		a.ytOpenLogin()
		return
	}
	want := !yp.detail.Liked
	yp.likeBusy = true
	vid := yp.video.ID
	svc := y.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		err := svc.SetLiked(ctx, vid, want)
		cancel()
		a.post(func() {
			yp.likeBusy = false
			if err != nil {
				a.toast = "操作失败：" + err.Error()
				return
			}
			yp.detail.Liked = want
			a.toast = onOff(want, "已点赞", "已取消点赞")
		})
	}()
}

func (a *app) ytToggleSubscribe(yp *ytPlayer) {
	y := a.yt
	if y == nil || y.svc == nil || yp == nil || yp.subBusy || yp.detail.ChannelID == "" {
		return
	}
	if !y.signedIn {
		a.ytOpenLogin()
		return
	}
	want := !yp.detail.Subscribed
	yp.subBusy = true
	cid := yp.detail.ChannelID
	svc := y.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		err := svc.SetSubscribed(ctx, cid, want)
		cancel()
		a.post(func() {
			yp.subBusy = false
			if err != nil {
				a.toast = "订阅操作失败：" + err.Error()
				return
			}
			yp.detail.Subscribed = want
			a.toast = onOff(want, "已订阅频道", "已取消订阅")
		})
	}()
}

func (a *app) ytAddToWatchLater(yp *ytPlayer) {
	y := a.yt
	if y == nil || y.svc == nil || yp == nil || yp.laterBusy {
		return
	}
	if !y.signedIn {
		a.ytOpenLogin()
		return
	}
	yp.laterBusy = true
	vid := yp.video.ID
	svc := y.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		err := svc.AddToWatchLater(ctx, vid)
		cancel()
		a.post(func() {
			yp.laterBusy = false
			if err != nil {
				a.toast = "加入稍后观看失败：" + err.Error()
				return
			}
			a.toast = "已加入稍后观看"
		})
	}()
}

func ytActiveCue(cues []yt.SubtitleCue, at time.Duration) (yt.SubtitleCue, bool) {
	if len(cues) == 0 {
		return yt.SubtitleCue{}, false
	}
	lo, hi := 0, len(cues)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		c := cues[mid]
		if at < c.Start {
			hi = mid - 1
		} else if at > c.End {
			lo = mid + 1
		} else {
			return c, true
		}
	}
	return yt.SubtitleCue{}, false
}

// --- 16:9 YouTube Watch Page UI ---

func (a *app) ytPlayerView(c *ui.Context, y *ytApp, p *ytPage) {
	yp := y.player
	if yp == nil {
		return
	}
	winW, winH := c.Size()
	if !yp.drawerInit {
		yp.drawerOpen = winW >= biliDrawerDefaultMinW
		yp.drawerInit = true
	}

	if a.theater {
		ui.Row(c.Key("yt-player-row")).Grow(1).AlignItems(ui.Stretch).Children(func() {
			a.ytStage(c, y, yp)
			if yp.drawerOpen {
				a.theaterSide(c, "yt-theater-drawer", sideW(winW), func() { a.ytDrawer(c, y, yp, sideW(winW)) })
			}
		})
		return
	}

	inset := biliPageInset(winW)
	ui.Row(c.Key("yt-player-row")).Grow(1).MinHeight(0).Padding(6, inset, 16, inset).Gap(18).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c.Key("yt-watch-main")).Grow(1).MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			a.ytWatchHeader(c, yp)
			a.ytStage(c, y, yp)
			a.ytWatchFoot(c, yp, winH)
		})
		if yp.drawerOpen {
			a.ytDrawer(c, y, yp, sideW(winW))
		}
	})
}

func (a *app) ytStage(c *ui.Context, y *ytApp, yp *ytPlayer) {
	radius := float32(10)
	if a.theater && !yp.drawerOpen {
		radius = 0
	}
	box := ui.Box(c.Key("yt-stage")).Grow(1).MinHeight(280).Radius(radius).Clip().Background(ui.RGB(0, 0, 0))
	if nativePlayer(yp.pl.vp) {
		box.Background(ui.Color{})
	}

	box.Children(func() {
		picture := ui.Box(c.Key("yt-picture")).Absolute().Top(0).Left(0).Right(0).Bottom(0).HandleInput(func(ev ui.InputEvent) bool {
			switch {
			case ev.Kind == ui.InputPointerDown && ev.Button == 0:
				return true
			case ev.Kind == ui.InputPointerUp && !ev.Canceled && ev.Button == 0:
				a.ytTogglePlay()
				return true
			}
			return false
		})

		bounds := box.Bounds()
		now := c.Now()
		px, py, over := box.PointerPosition()
		overBar := over && bounds.H > 0 && py >= bounds.H-72
		overOverlay := over && !a.clear && yp.hud.overlayHovered
		pinned := yp.paused || yp.dragging || yp.loading || yp.errMsg != "" ||
			yp.qualityOpen || yp.speedOpen || yp.volumeOpen || yp.subtitleOpen || overBar || overOverlay
		wantControls, hideIn := yp.hud.want(yp.stageKey(), now, px, py, over, pinned)
		if hideIn > 0 {
			c.After(hideIn)
		}
		alpha := box.AnimateTo("yt-controls-alpha", onOff(wantControls, float32(1), float32(0)), ui.Animation{Duration: 200 * time.Millisecond})
		if !wantControls {
			box.Cursor(ui.CursorNone)
			picture.Cursor(ui.CursorNone)
		}

		picture.Children(func() {
			if yp.pl.vp != nil {
				a.mainVideo.video(c, yp.pl.vp, false, ui.Element{}, radius).Fill().Fit(ui.Contain)
			}
			if !videoPictureReady(yp.pl.vp) && y != nil && y.img != nil && yp.video.Cover != "" {
				ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGB(0, 0, 0)).PassThrough().Children(func() {
					if bmp := y.img.get(yp.video.Cover); bmp != nil {
						ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Contain).PassThrough()
					}
				})
			}
			if yp.paused && yp.pl.vp != nil && yp.errMsg == "" {
				ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().Children(func() {
					ui.Icon(c, iconPlay).Size(60, 60).TextColor(white).Opacity(0.85)
				})
			}
		})

		at := yp.at()
		dur := yp.duration()
		if yp.pl.vp != nil && yp.errMsg == "" {
			if err := yp.pl.vp.Err(); err != nil && !errors.Is(err, io.EOF) {
				yp.errMsg = err.Error()
				yp.releasePlayer()
			}
		}
		if yp.pl.vp != nil && !yp.paused {
			yp.lastAt = at
			yp.resume = at
			if dur > 0 && at >= dur-500*time.Millisecond && !yp.seeking {
				yp.finished = true
				yp.paused = true
				yp.pauseMedia()
			}
		}

		// Native bilingual / Chinese subtitle overlay above HUD.
		if !a.clear && !a.subtitlesOff && yp.activeSubIdx >= 0 && len(yp.subCues) > 0 {
			if cue, ok := ytActiveCue(yp.subCues, at); ok {
				bottomOffset := float32(20)
				if alpha > 0.05 {
					bottomOffset = 74
				}
				ui.Column(c.Key("yt-sub-overlay")).Absolute().Left(32).Right(32).Bottom(bottomOffset).
					AlignItems(ui.Center).PassThrough().ZIndex(12).Children(func() {
					ui.Column(c).Padding(6, 14).Gap(3).Radius(8).AlignItems(ui.Center).
						Background(ui.RGBA(0, 0, 0, 0.72)).PassThrough().Children(func() {
						if cue.Translated != "" && cue.Translated != cue.Text {
							ui.Text(c, cue.Translated).FontSize(16).FontWeight(600).TextColor(white)
							if yp.subBilingual {
								ui.Text(c, cue.Text).FontSize(12.5).TextColor(ui.RGBA(255, 255, 255, 0.78))
							}
						} else {
							ui.Text(c, cue.Text).FontSize(15.5).FontWeight(500).TextColor(white)
						}
					})
				})
			}
		}

		// Loading / Error overlay.
		if yp.seekWait.spinning(c, yp.pl.vp != nil && !yp.paused && !yp.finished, at) {
			seekSpinner(c, "yt-seek-wait")
		}
		if yp.loading {
			ui.Column(c.Key("yt-loading")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().Gap(8).
				Background(ui.RGBA(0, 0, 0, 0.45)).ZIndex(14).Children(func() {
				ui.Text(c, ytFirstNonEmpty(yp.status, "正在载入…")).FontSize(13.5).FontWeight(500).TextColor(white)
			})
		} else if yp.errMsg != "" {
			ui.Column(c.Key("yt-err")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().Gap(12).PaddingX(24).
				Background(ui.RGBA(0, 0, 0, 0.72)).ZIndex(14).Children(func() {
				ui.Text(c, yp.errMsg).FontSize(13.5).TextColor(white).MaxLines(4)
				ui.Row(c).Gap(10).Children(func() {
					if yp.signIn && ui.Button(c.Key("yt-verify"), "登录验证").Clicked() {
						a.ytOpenVerify(yp)
					}
					if ui.Button(c.Key("yt-retry"), "重试").Clicked() {
						a.ytLoadWatchAndPlay(yp, yp.resume)
					}
					if ui.Button(c.Key("yt-open-ext"), "在浏览器打开").Clicked() {
						u := "https://www.youtube.com/watch?v=" + yp.video.ID
						go func() { _ = openExternalBrowser(u) }()
					}
				})
			})
		}

		// Bottom playback HUD + Popovers.
		if alpha > 0.01 && !a.clear {
			if a.theater {
				padL, padR := a.windowButtonsInset(c, 12)
				ui.Row(c.Key("yt-theater-top")).Absolute().Top(12).Left(padL).Right(padR).Gap(8).AlignItems(ui.Center).
					Opacity(alpha).ZIndex(16).Children(func() {
					if iconButton(c.Key("yt-theater-back"), iconBack, 18, white, "退出剧场模式").Clicked() {
						a.toggleTheater()
					}
					ui.Text(c, ytFirstNonEmpty(yp.detail.Title, yp.video.Title)).FontSize(14).FontWeight(600).TextColor(white).SingleLine().MaxWidth(480).Shrink(1).MinWidth(0)
				})
			}
			a.ytControlsBar(c, yp, at, dur, alpha)
		}
		yp.hud.overlayHovered = a.ytStagePopovers(c, yp)
	})
}

func (a *app) ytControlsBar(c *ui.Context, yp *ytPlayer, at, dur time.Duration, alpha float32) {
	ui.Column(c.Key("yt-hud")).Absolute().Left(0).Right(0).Bottom(0).Padding(22, 14, 10, 14).Gap(6).
		Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.82), 180).Opacity(alpha).ZIndex(16).Children(func() {
		// Scrubber bar with chapter markers.
		frac := float32(0)
		if yp.dragging {
			frac = yp.dragAt
		} else if dur > 0 {
			frac = float32(min(1, max(0, float64(at)/float64(dur))))
		}
		bar := ui.Box(c.Key("yt-scrub")).FillWidth().Height(14).Cursor(ui.CursorPointer).Label("进度")
		w := bar.Bounds().W
		bar.HandleInput(func(ev ui.InputEvent) bool {
			if w <= 0 || dur <= 0 || yp.pl.vp == nil {
				return false
			}
			f := min(1, max(0, ev.X/w))
			switch ev.Kind {
			case ui.InputPointerDown:
				if ev.Button == 0 {
					yp.dragging = true
					yp.dragAt = f
					return true
				}
			case ui.InputPointerMove:
				if yp.dragging {
					yp.dragAt = f
					return true
				}
			case ui.InputPointerUp:
				if yp.dragging {
					yp.dragging = false
					if !ev.Canceled {
						yp.jump(time.Duration(float64(dur) * float64(f)))
					}
					return true
				}
			}
			return false
		})
		bar.Children(func() {
			ui.Box(c).Absolute().Left(0).Right(0).Top(5).Height(4).Radius(2).Background(ui.RGBA(255, 255, 255, 0.25))
			if w > 0 {
				fillW := w * frac
				ui.Box(c).Absolute().Left(0).Top(5).Width(fillW).Height(4).Radius(2).Background(pal.accent)
				// Chapter divider ticks.
				if dur > 0 && len(yp.detail.Chapters) > 1 {
					totalSec := dur.Seconds()
					for _, ch := range yp.detail.Chapters {
						if ch.StartSec <= 0 || float64(ch.StartSec) >= totalSec {
							continue
						}
						tx := float32(float64(ch.StartSec)/totalSec) * w
						ui.Box(c).Absolute().Left(tx).Top(4).Width(2).Height(6).Background(ui.RGBA(0, 0, 0, 0.65))
					}
				}
				ui.Box(c).Absolute().Left(max(0, fillW-6)).Top(1).Size(12, 12).Radius(6).Background(white)
			}
		})

		// Controls row.
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			playIcon := onOff(yp.paused, iconPlay, iconPause)
			if iconButton(c.Key("yt-play-btn"), playIcon, 18, white, "播放/暂停").Clicked() {
				a.ytTogglePlay()
			}
			ui.Text(c, fmt.Sprintf("%s / %s", formatClock(at), formatClock(dur))).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.9)).SingleLine()
			if len(yp.detail.Chapters) > 0 {
				if curCh := ytCurrentChapter(yp.detail.Chapters, int(at.Seconds())); curCh != "" {
					ui.Text(c, "· "+curCh).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.72)).SingleLine().MaxWidth(240)
				}
			}
			ui.Spacer(c)

			// Subtitles button.
			if len(yp.subtitles) > 0 {
				subLbl := "字幕"
				if yp.activeSubIdx >= 0 && yp.activeSubIdx < len(yp.subtitles) {
					subLbl = "CC " + yp.subtitles[yp.activeSubIdx].Lang
				}
				if ytHudPill(c, "yt-sub-btn", subLbl, yp.activeSubIdx >= 0 && !a.subtitlesOff) {
					yp.subtitleOpen = !yp.subtitleOpen
					yp.qualityOpen, yp.speedOpen, yp.volumeOpen = false, false, false
				}
			}

			// Quality button.
			qLbl := yt.QualityLabel(yp.curHeight, yp.curFPS)
			if ytHudPill(c, "yt-q-btn", qLbl, yp.qualityOpen) {
				yp.qualityOpen = !yp.qualityOpen
				yp.speedOpen, yp.volumeOpen, yp.subtitleOpen = false, false, false
			}

			// Speed button.
			sp := a.playSpeed()
			sLbl := "倍速"
			if math.Abs(sp-1) > 0.01 {
				sLbl = fmt.Sprintf("%.2gx", sp)
			}
			if ytHudPill(c, "yt-sp-btn", sLbl, yp.speedOpen) {
				yp.speedOpen = !yp.speedOpen
				yp.qualityOpen, yp.volumeOpen, yp.subtitleOpen = false, false, false
			}

			// Volume button.
			volIcon := onOff(a.muted || a.volume <= 0.01, iconMuted, iconVolume)
			if iconButton(c.Key("yt-vol-btn"), volIcon, 17, white, "音量").Clicked() {
				yp.volumeOpen = !yp.volumeOpen
				yp.qualityOpen, yp.speedOpen, yp.subtitleOpen = false, false, false
			}

			// Theater / Fullscreen buttons.
			if ytHudPill(c, "yt-theater-btn", onOff(a.theater, "退出剧场", "剧场"), a.theater) {
				a.toggleTheater()
			}
			if iconButton(c.Key("yt-fs-btn"), onOff(a.fullScreen(), iconShrink, iconExpand), 16, white, "全屏").Clicked() {
				a.toggleFullScreen()
			}
		})
	})
}

func ytHudPill(c *ui.Context, key, label string, active bool) bool {
	btn := ui.ButtonBase(c.Key(key)).Height(26).PaddingX(9).Radius(6).Center().FocusRing(false).Label(label)
	bg := ui.RGBA(255, 255, 255, 0.12)
	if active {
		bg = pal.accent.Alpha(0.85)
	} else if btn.Hovered() {
		bg = ui.RGBA(255, 255, 255, 0.22)
	}
	btn.Background(bg).Children(func() {
		ui.Text(c, label).FontSize(12).FontWeight(600).TextColor(white).SingleLine()
	})
	return btn.Clicked()
}

func ytCurrentChapter(chaps []yt.Chapter, sec int) string {
	cur := ""
	for _, ch := range chaps {
		if ch.StartSec <= sec {
			cur = ch.Title
		} else {
			break
		}
	}
	return cur
}

func (a *app) ytStagePopovers(c *ui.Context, yp *ytPlayer) bool {
	hovered := false
	if yp.qualityOpen {
		pop := ui.Column(c.Key("yt-q-pop")).Absolute().Right(120).Bottom(62).Width(120).Padding(6).Gap(3).Radius(10).
			Background(ui.RGBA(20, 22, 28, 0.94)).Border(1, ui.RGBA(255, 255, 255, 0.12)).ZIndex(24)
		if pop.Hovered() {
			hovered = true
		}
		pop.Children(func() {
			addOpt := func(h int, lbl string) {
				on := (h == 0 && yp.wantHeight == 0) || (h > 0 && yp.wantHeight == h)
				btn := ui.ButtonBase(c.Key(fmt.Sprintf("ytq:%d", h))).Height(28).PaddingX(10).Radius(6).
					Justify(ui.Start).AlignItems(ui.Center).FocusRing(false).Label(lbl)
				if on {
					btn.Background(pal.accent.Alpha(0.25))
				} else if btn.Hovered() {
					btn.Background(ui.RGBA(255, 255, 255, 0.10))
				}
				btn.Children(func() {
					ui.Text(c, lbl).FontSize(12.5).FontWeight(onOff(on, 600, 400)).TextColor(onOff(on, pal.accent, white)).SingleLine()
				})
				if btn.Clicked() {
					yp.qualityOpen = false
					if yp.wantHeight != h {
						yp.wantHeight = h
						a.ytLoadWatchAndPlay(yp, yp.at())
					}
				}
			}
			addOpt(0, "自动")
			for _, h := range yp.heights {
				addOpt(h, yt.QualityLabel(h, 0))
			}
		})
	}
	if yp.speedOpen {
		pop := ui.Column(c.Key("yt-sp-pop")).Absolute().Right(80).Bottom(62).Width(92).Padding(6).Gap(3).Radius(10).
			Background(ui.RGBA(20, 22, 28, 0.94)).Border(1, ui.RGBA(255, 255, 255, 0.12)).ZIndex(24)
		if pop.Hovered() {
			hovered = true
		}
		pop.Children(func() {
			for _, sp := range speeds {
				on := math.Abs(a.playSpeed()-sp) < 0.01
				lbl := fmt.Sprintf("%.2gx", sp)
				btn := ui.ButtonBase(c.Key("ytsp:" + lbl)).Height(28).PaddingX(10).Radius(6).Center().FocusRing(false).Label(lbl)
				if on {
					btn.Background(pal.accent.Alpha(0.25))
				} else if btn.Hovered() {
					btn.Background(ui.RGBA(255, 255, 255, 0.10))
				}
				btn.Children(func() {
					ui.Text(c, lbl).FontSize(12.5).FontWeight(onOff(on, 600, 400)).TextColor(onOff(on, pal.accent, white))
				})
				if btn.Clicked() {
					yp.speedOpen = false
					a.setSpeed(sp)
				}
			}
		})
	}
	if yp.subtitleOpen {
		pop := ui.Column(c.Key("yt-sub-pop")).Absolute().Right(170).Bottom(62).Width(210).Padding(6).Gap(3).Radius(10).
			Background(ui.RGBA(20, 22, 28, 0.94)).Border(1, ui.RGBA(255, 255, 255, 0.12)).ZIndex(24)
		if pop.Hovered() {
			hovered = true
		}
		pop.Children(func() {
			// Off option + bilingual toggle
			offBtn := ui.ButtonBase(c.Key("ytsub:off")).Height(28).PaddingX(10).Radius(6).Justify(ui.Start).AlignItems(ui.Center).FocusRing(false).Label("关闭字幕")
			if yp.activeSubIdx < 0 {
				offBtn.Background(pal.accent.Alpha(0.25))
			} else if offBtn.Hovered() {
				offBtn.Background(ui.RGBA(255, 255, 255, 0.10))
			}
			offBtn.Children(func() {
				ui.Text(c, "关闭字幕").FontSize(12.5).TextColor(onOff(yp.activeSubIdx < 0, pal.accent, white))
			})
			if offBtn.Clicked() {
				a.ytSelectSubtitle(yp, -1)
			}

			biBtn := ui.ButtonBase(c.Key("ytsub:bi")).Height(28).PaddingX(10).Radius(6).Justify(ui.Start).AlignItems(ui.Center).FocusRing(false).Label("双语显示")
			if biBtn.Hovered() {
				biBtn.Background(ui.RGBA(255, 255, 255, 0.10))
			}
			biBtn.Children(func() {
				ui.Text(c, onOff(yp.subBilingual, "✓ 中英双语字幕", "  仅显示译文")).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.85))
			})
			if biBtn.Clicked() {
				yp.subBilingual = !yp.subBilingual
			}

			ui.Box(c).FillWidth().Height(1).Background(ui.RGBA(255, 255, 255, 0.12))
			for i, tr := range yp.subtitles[:min(10, len(yp.subtitles))] {
				on := yp.activeSubIdx == i
				lbl := tr.Name
				if tr.Auto {
					lbl += " (自动)"
				}
				btn := ui.ButtonBase(c.Key(fmt.Sprintf("ytsub:%d", i))).Height(28).PaddingX(10).Radius(6).Justify(ui.Start).AlignItems(ui.Center).FocusRing(false).Label(lbl)
				if on {
					btn.Background(pal.accent.Alpha(0.25))
				} else if btn.Hovered() {
					btn.Background(ui.RGBA(255, 255, 255, 0.10))
				}
				btn.Children(func() {
					ui.Text(c, lbl).FontSize(12).TextColor(onOff(on, pal.accent, white)).SingleLine()
				})
				if btn.Clicked() {
					a.ytSelectSubtitle(yp, i)
				}
			}
		})
	}
	if yp.volumeOpen {
		pop := ui.Column(c.Key("yt-vol-pop")).Absolute().Right(52).Bottom(62).Width(144).Padding(10).Gap(8).Radius(10).
			Background(ui.RGBA(20, 22, 28, 0.94)).Border(1, ui.RGBA(255, 255, 255, 0.12)).ZIndex(24)
		if pop.Hovered() {
			hovered = true
		}
		pop.Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("音量 %d%%", int(math.Round(a.loudness()*100)))).FontSize(12).TextColor(white).Grow(1)
				if ui.Button(c.Key("yt-mute-toggle"), onOff(a.muted, "取消静音", "静音")).Clicked() {
					if a.volume == 0 && a.muted {
						a.volume = 0.5
					}
					a.setVolume(a.volume, !a.muted)
				}
			})
			vol := a.volume
			if a.muted {
				vol = 0
			}
			const knob, track = 12, 4
			sl := ui.SliderBase(c.Key("yt-vol-slider"), &vol, 0, 1).FillWidth().Height(knob + 8).PaddingX(knob / 2).Step(0.01).
				FocusRing(false).Label("音量大小")
			if sl.Changed() {
				a.setVolume(vol, vol <= 0.001)
			}
			sl.Draw(func(p *ui.Painter, r ui.Rect) {
				left, right := r.X+knob/2, r.X+r.W-knob/2
				y := r.Y + (r.H-track)/2
				x := left + (right-left)*float32(vol)
				p.Fill(ui.Rect{X: left - track/2, Y: y, W: right - left + track, H: track}, ui.RGBA(255, 255, 255, 0.22), track/2)
				p.Fill(ui.Rect{X: left - track/2, Y: y, W: x - left + track/2, H: track}, pal.accent, track/2)
				p.Fill(ui.Rect{X: x - knob/2, Y: r.Y + (r.H-knob)/2, W: knob, H: knob}, white, knob/2)
			})
		})
	}
	return hovered
}

// watchFootMaxHeight is how tall what reads under a player's stage, its
// description and buttons, grows in a window winH tall, B 站's and
// YouTube's: a long description, opened, scrolls there rather than crushing
// the stage.
func watchFootMaxHeight(winH float32, descOpen bool) float32 {
	if winH <= 0 {
		if descOpen {
			return 320
		}
		return 220
	}
	avail := max(float32(360), winH-76)
	if descOpen {
		return min(float32(400), max(float32(220), avail*0.45))
	}
	return min(float32(260), max(float32(170), avail*0.34))
}

// ytWatchHeader is the title over the stage and how the video has done, as
// B 站's (biliWatchHeader).
func (a *app) ytWatchHeader(c *ui.Context, yp *ytPlayer) {
	ui.Column(c.Key("yt-watch-head")).Padding(0, 2, 10, 2).Gap(5).Children(func() {
		ui.Text(c, ytFirstNonEmpty(yp.detail.Title, yp.video.Title, yp.video.ID)).FontSize(18.5).FontWeight(700).
			TextColor(pal.strong).SingleLine()
		ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
			if v := ytFirstNonEmpty(yp.detail.ViewText, yp.video.ViewText); v != "" {
				ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, iconPlay).Size(10, 10).TextColor(pal.faint)
					ui.Text(c, v).FontSize(12).TextColor(pal.faint).SingleLine()
				})
			}
			if p := ytFirstNonEmpty(yp.detail.PublishText, yp.video.PublishText); p != "" {
				ui.Text(c, p).FontSize(12).TextColor(pal.faint).SingleLine()
			}
		})
	})
}

// ytWatchFoot reads under the stage as B 站's does (biliWatchToolbarAndDesc):
// what the video is about, then what to do with it. A long description,
// opened, scrolls in the room watchFootMaxHeight leaves.
func (a *app) ytWatchFoot(c *ui.Context, yp *ytPlayer, winH float32) {
	ui.Scroll(c.Key("yt-below-stage:"+yp.video.ID)).MaxHeight(watchFootMaxHeight(winH, yp.descOpen)).Shrink(0).FillWidth().
		AlignItems(ui.Stretch).Padding(16, 2, 0, 2).Gap(14).TrackScroll(&yp.belowScroll).Children(func() {
		if desc := strings.TrimSpace(yp.detail.FullDescription); desc != "" {
			btn := ui.ButtonBase(c.Key("yt-desc-toggle")).Column().FillWidth().AlignItems(ui.Stretch).FocusRing(false).Label("简介")
			btn.Children(func() {
				lines := onOff(yp.descOpen, 0, 2)
				if biliLinkPattern.MatchString(desc) { // its links open where they point, as a comment's
					a.biliCommentRuns(c, nil, bili.Comment{Content: desc}, 13, lines)
					return
				}
				ui.Text(c, desc).FontSize(13).TextColor(onOff(btn.Hovered(), pal.text, pal.muted)).MaxLines(lines)
			})
			if btn.Clicked() {
				yp.descOpen = !yp.descOpen
				yp.belowScroll.Y = 0
			}
		}
		ui.Row(c.Key("yt-watch-actions")).Gap(4).AlignItems(ui.Center).Children(func() {
			if watchStat(c, "yt-act-like", onOff(yp.detail.Liked, iconThumbFill, iconThumb), "点赞",
				ytFirstNonEmpty(yp.detail.LikesText, "点赞"), yp.detail.Liked, yp.likeBusy).Clicked() {
				a.ytToggleLike(yp)
			}
			ui.Box(c).Width(1).Height(22).Margin(0, 8).Background(pal.hairline)
			if watchQuiet(c, "yt-act-later", iconLater, "稍后观看").Clicked() {
				a.ytAddToWatchLater(yp)
			}
			if watchQuiet(c, "yt-act-browser", iconGlobe, "浏览器打开").Clicked() {
				u := "https://www.youtube.com/watch?v=" + yp.video.ID
				go func() { _ = openExternalBrowser(u) }()
			}
			ui.Spacer(c)
			if !yp.drawerOpen && openSideButton(c, "yt-open-drawer") {
				yp.drawerOpen = true
			}
		})
	})
}

func (a *app) ytActionPill(c *ui.Context, key, label string, active bool) bool {
	btn := ui.ButtonBase(c.Key(key)).Height(32).PaddingX(12).Radius(16).Center().FocusRing(false).Label(label)
	if active {
		btn.Background(pal.accent.Alpha(0.16)).Border(1, pal.accent.Alpha(0.45))
	} else {
		btn.Background(onOff(btn.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(12.5).FontWeight(500).TextColor(onOff(active, pal.accent, pal.text)).SingleLine()
	})
	return btn.Clicked()
}

// ytDrawer is the side panel as B 站's (biliDrawer): the channel, then the
// chapters, comments and related videos under tabs, apart by hairlines.
func (a *app) ytDrawer(c *ui.Context, y *ytApp, yp *ytPlayer, width float32) {
	ui.Column(c.Key("yt-drawer")).Width(width).MinHeight(0).Radius(12).Clip().
		Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
		ui.Row(c.Key("yt-drawer-head")).Padding(12, 12, 12, 16).Gap(10).AlignItems(ui.Center).Children(func() {
			name := ytFirstNonEmpty(yp.detail.Author, yp.video.Author, "YouTube 频道")
			ch := ui.ButtonBase(c.Key("yt-watch-ch")).Row().Grow(1).Shrink(1).MinWidth(0).Gap(10).
				AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label("频道主页")
			ch.Children(func() {
				a.ytAvatar(c, y, yp.detail.AuthorAvatar, name, 34)
				ui.Column(c).Gap(2).Shrink(1).MinWidth(0).Children(func() {
					ui.Text(c, name).FontSize(14).FontWeight(600).
						TextColor(onOff(ch.Hovered(), pal.accent, pal.strong)).SingleLine()
					if yp.detail.SubCountText != "" {
						ui.Text(c, yp.detail.SubCountText).FontSize(12).TextColor(pal.muted).SingleLine()
					}
				})
			})
			if ch.Clicked() && yp.detail.ChannelID != "" {
				a.ytOpenChannel(yp.detail.ChannelID, yp.detail.Author, yp.detail.AuthorAvatar)
			}
			if yp.detail.ChannelID != "" && followPill(c, "yt-sub-action", onOff(yp.detail.Subscribed, "已订阅", "+ 订阅"), yp.detail.Subscribed, yp.subBusy) {
				a.ytToggleSubscribe(yp)
			}
			if iconButton(c.Key("yt-close-drawer"), iconClose, 14, pal.muted, "收起侧栏").Clicked() {
				yp.drawerOpen = false
			}
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)

		type tabSpec struct {
			idx        int
			key, label string
		}
		var tabs []tabSpec
		if n := len(yp.detail.Chapters); n > 0 {
			tabs = append(tabs, tabSpec{ytDrawerTabChapters, "ch", fmt.Sprintf("章节 %d", n)})
		} else if yp.drawerTab == ytDrawerTabChapters {
			yp.drawerTab = ytDrawerTabComments
		}
		cmLbl := "评论"
		if yp.comments != nil && yp.comments.total != "" {
			cmLbl = "评论 " + yp.comments.total
		}
		tabs = append(tabs, tabSpec{ytDrawerTabComments, "cm", cmLbl}, tabSpec{ytDrawerTabRelated, "rel", "相关推荐"})
		ui.Row(c.Key("yt-drawer-tabs")).Height(42).PaddingX(14).Gap(18).AlignItems(ui.Center).Children(func() {
			for _, tb := range tabs {
				if a.biliUnderlineTab(c, "yt-dtab:"+tb.key, tb.label, yp.drawerTab == tb.idx) {
					yp.drawerTab = tb.idx
					if tb.idx == ytDrawerTabComments && yp.comments != nil && !yp.comments.loaded && !yp.comments.loading && yp.comments.token != "" {
						a.ytLoadComments(yp, true)
					}
				}
			}
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)

		switch yp.drawerTab {
		case ytDrawerTabComments:
			a.ytDrawerComments(c, y, yp)
		case ytDrawerTabChapters:
			a.ytDrawerChapters(c, yp, width)
		default:
			a.ytDrawerRelated(c, y, yp, width)
		}
	})
}

// ytDrawerRelated is 相关推荐 in rows as B 站's (sideRow).
func (a *app) ytDrawerRelated(c *ui.Context, y *ytApp, yp *ytPlayer, width float32) {
	items := yp.detail.Related
	if len(items) == 0 {
		ui.Column(c.Key("yt-rel-empty")).Grow(1).Center().Padding(20).Children(func() {
			ui.Text(c, "暂无相关推荐").FontSize(12.5).TextColor(pal.faint)
		})
		return
	}
	yp.relatedList.KeepOffset = true
	ui.List(c.Key("yt-rel-list"), &yp.relatedList, len(items), func(i int) {
		v := items[i]
		var cover *ui.Bitmap
		if y.img != nil && v.Cover != "" {
			cover = y.img.getSized(v.Cover, thumbEdge)
		}
		row := sideRow(c, "ytrel:"+v.ID, v.Title, true, cover, v.DurationText, width, false, func() {
			ui.Text(c, v.Author).FontSize(12).TextColor(pal.faint).SingleLine()
			if v.ViewText != "" {
				ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, iconPlay).Size(10, 10).TextColor(pal.faint)
					ui.Text(c, v.ViewText).FontSize(12).TextColor(pal.faint).SingleLine()
				})
			}
		})
		if row.Hovered() {
			a.ytNoteCardHover(c, v)
		}
		if row.Clicked() {
			a.ytOpenVideo(v)
		}
	}).Grow(1).Padding(4, 8, 12, 8)
}

// ytDrawerChapters are the chapters as B 站's 选集 without covers: the title,
// and where it starts under it; the one playing tinted.
func (a *app) ytDrawerChapters(c *ui.Context, yp *ytPlayer, width float32) {
	chaps := yp.detail.Chapters
	curSec := int(yp.at().Seconds())
	yp.chapList.KeepOffset = true
	ui.List(c.Key("yt-chap-list"), &yp.chapList, len(chaps), func(i int) {
		ch := chaps[i]
		nextStart := math.MaxInt
		if i+1 < len(chaps) {
			nextStart = chaps[i+1].StartSec
		}
		active := curSec >= ch.StartSec && curSec < nextStart
		if sideRow(c, fmt.Sprintf("ytch:%d", i), ch.Title, false, nil, "", width, active, func() {
			ui.Text(c, formatClock(time.Duration(ch.StartSec)*time.Second)).FontSize(12).
				TextColor(onOff(active, pal.accent, pal.faint)).SingleLine()
		}).Clicked() {
			yp.jump(time.Duration(ch.StartSec) * time.Second)
		}
	}).Grow(1).Padding(4, 8, 12, 8)
}

func (a *app) ytDrawerComments(c *ui.Context, y *ytApp, yp *ytPlayer) {
	cf := yp.comments
	if cf == nil {
		return
	}
	n := len(cf.items)
	cf.list.KeepOffset = true
	ui.List(c.Key("yt-cm-list"), &cf.list, n+1, func(i int) {
		if i >= n-2 && cf.hasMore && !cf.loading && cf.err == "" && cf.cont != "" {
			a.ytLoadComments(yp, false)
		}
		if i == n {
			ui.Column(c.Key("yt-cm-foot")).Padding(12, 14, 20, 14).AlignItems(ui.Center).Gap(6).Children(func() {
				switch {
				case cf.err != "":
					ui.Text(c, cf.err).FontSize(12).TextColor(pal.faint).TextAlign(ui.Center)
				case cf.loading:
					ui.Text(c, "正在加载评论…").FontSize(12).TextColor(pal.faint)
				case n == 0:
					ui.Text(c, "暂无评论").FontSize(12).TextColor(pal.faint)
				case !cf.hasMore:
					ui.Text(c, "没有更多评论了").FontSize(11.5).TextColor(pal.faint)
				}
			})
			return
		}
		a.ytCommentItem(c, y, yp, cf.items[i])
	}).Grow(1)
}

// ytCommentItem is a comment as B 站's (biliCommentItem), in the scale every
// comment list draws in: who wrote it, what, when and its likes, then its
// replies.
func (a *app) ytCommentItem(c *ui.Context, y *ytApp, yp *ytPlayer, cm yt.Comment) {
	ui.Column(c.Key("ytcm:"+cm.ID)).Padding(14, cmPadX, 0, cmPadX).Children(func() {
		ui.Row(c).Gap(cmGap).AlignItems(ui.Start).Children(func() {
			a.ytAvatar(c, y, cm.Avatar, cm.Author, cmAvatar)
			ui.Column(c).Gap(6).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				ytCommenterLine(c, yp, cm, cmText-2)
				a.ytCommentText(c, cm.Text, cmText)
				ytCommentMeta(c, cm)
				a.ytCommentReplies(c, y, yp, cm)
			})
		})
		ui.Box(c).Height(1).Background(pal.hairline).Margin(14, 0, 0, cmAvatar+cmGap)
	})
}

// ytCommenterLine is who wrote cm, marked when it is the channel's own or
// pinned.
func ytCommenterLine(c *ui.Context, yp *ytPlayer, cm yt.Comment, size float32) {
	ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
		ui.Text(c, ytFirstNonEmpty(cm.Author, "YouTube 用户")).FontSize(size).FontWeight(600).TextColor(pal.muted).SingleLine().Shrink(1).MinWidth(0)
		if cm.ChannelID != "" && cm.ChannelID == yp.detail.ChannelID {
			biliTag(c, "作者", white, pal.accent)
		}
		if cm.Pinned {
			biliTag(c, "置顶", pal.accent, pal.accent.Alpha(0.14))
		}
	})
}

func (a *app) ytCommentText(c *ui.Context, text string, size float32) {
	if biliLinkPattern.MatchString(text) {
		a.biliCommentRuns(c, nil, bili.Comment{Content: text}, size, 0)
		return
	}
	ui.Text(c, text).FontSize(size).LineHeight(cmLineHeight).TextColor(pal.text)
}

// ytCommentMeta is when cm was written and its likes, as B 站's meta line.
func ytCommentMeta(c *ui.Context, cm yt.Comment) {
	ui.Row(c).Height(26).Gap(4).AlignItems(ui.Center).Children(func() {
		ui.Text(c, cm.TimeText).FontSize(cmSmall).TextColor(pal.faint).SingleLine().Grow(1).Shrink(1).MinWidth(0)
		if cm.Likes != "" && cm.Likes != "0" {
			ui.Row(c).Gap(4).PaddingX(6).AlignItems(ui.Center).Children(func() {
				ui.Icon(c, iconThumb).Size(14, 14).TextColor(pal.faint)
				ui.Text(c, cm.Likes).FontSize(cmSmall).TextColor(pal.faint)
			})
		}
	})
}

// ytCommentReplies are the replies to cm once opened, in a tinted box as
// B 站's thread, a page at a time.
func (a *app) ytCommentReplies(c *ui.Context, y *ytApp, yp *ytPlayer, cm yt.Comment) {
	if cm.ReplyToken == "" {
		return
	}
	th := yp.comments.threads[cm.ID]
	if th == nil || !th.open {
		if biliTextButton(c, "ytrep:"+cm.ID, fmt.Sprintf("共 %d 条回复 ›", max(1, cm.ReplyCount))) {
			a.ytToggleReplies(yp, cm)
		}
		return
	}
	ui.Column(c.Key("ytth:"+cm.ID)).Margin(4, 0, 0, 0).Padding(12, 12, 8, 12).Gap(14).Radius(8).
		Background(pal.hover).Children(func() {
		for _, rep := range th.items {
			ui.Row(c.Key("ytri:" + rep.ID)).Gap(10).AlignItems(ui.Start).Children(func() {
				a.ytAvatar(c, y, rep.Avatar, rep.Author, cmReplyAvatar)
				ui.Column(c).Gap(4).Grow(1).Shrink(1).MinWidth(0).Children(func() {
					ytCommenterLine(c, yp, rep, cmReplyText-2)
					a.ytCommentText(c, rep.Text, cmReplyText)
					ytCommentMeta(c, rep)
				})
			})
		}
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			switch {
			case th.loading:
				ui.Text(c, "正在加载回复…").FontSize(cmLink).TextColor(pal.faint)
			case th.err != "":
				ui.Text(c, th.err).FontSize(cmLink).TextColor(pal.accent).Shrink(1)
			case th.hasMore && th.cont != "":
				if biliTextButton(c, "ytmore:"+cm.ID, "加载更多回复") {
					a.ytLoadReplies(yp, th)
				}
			}
			if biliTextButton(c, "ytrep:"+cm.ID, "收起回复") {
				a.ytToggleReplies(yp, cm)
			}
		})
	})
}

func formatClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int(d.Seconds())
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func ytSupportsAV1Hardware() bool {
	// Conservative default: keep H.264/AVC baseline across platforms; future
	// enhancement can probe VTIsHardwareDecodeSupported('av01') on M3+ macOS.
	return runtime.GOOS == ""
}
