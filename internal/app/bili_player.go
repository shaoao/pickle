package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/bili"
	"douyin/internal/dy"
	"douyin/internal/media"
)

const (
	biliDrawerWidth       = 360
	biliDrawerDefaultMinW = 1060

	biliDrawerTabParts    = 0
	biliDrawerTabComments = 1
	biliDrawerTabDanmaku  = 2
	biliDrawerTabRelated  = 3
)

type biliReplyThread struct {
	open    bool
	items   []bili.Comment
	seen    map[int64]bool
	page    int
	hasMore bool
	loaded  bool
	loading bool
	err     string
	gen     int
}

func (th *biliReplyThread) appendUnique(items []bili.Comment) {
	if th.seen == nil {
		th.seen = map[int64]bool{}
	}
	for _, it := range items {
		if it.RPID > 0 {
			if th.seen[it.RPID] {
				continue
			}
			th.seen[it.RPID] = true
		}
		th.items = append(th.items, it)
	}
}

type biliCommentFeed struct {
	aid          int64
	sortMode     int // 3 = hot, 2 = latest
	items        []bili.Comment
	seen         map[int64]bool
	total        int64
	offset       string
	hasMore      bool
	guestLimited bool
	loaded       bool
	loading      bool
	err          string
	gen          int
	threads      map[int64]*biliReplyThread
	unfolded     map[int64]bool // long comments shown whole
	list         ui.ListState
}

func newBiliCommentFeed(aid int64) *biliCommentFeed {
	return &biliCommentFeed{
		aid:      aid,
		sortMode: 3,
		seen:     map[int64]bool{},
		threads:  map[int64]*biliReplyThread{},
	}
}

func (f *biliCommentFeed) reset(aid int64, sortMode int) {
	f.gen++
	f.aid = aid
	f.sortMode = sortMode
	f.items = nil
	f.seen = map[int64]bool{}
	f.total = 0
	f.offset = ""
	f.hasMore = false
	f.guestLimited = false
	f.loaded = false
	f.loading = false
	f.err = ""
	f.threads = map[int64]*biliReplyThread{}
	f.unfolded = nil
	f.list = ui.ListState{}
}

func (f *biliCommentFeed) appendUnique(items []bili.Comment) {
	if f.seen == nil {
		f.seen = map[int64]bool{}
	}
	for _, it := range items {
		if it.RPID > 0 {
			if f.seen[it.RPID] {
				continue
			}
			f.seen[it.RPID] = true
		}
		f.items = append(f.items, it)
	}
}

// find is the comment or reply rpid wherever the feed shows it: a top-level
// comment, a reply previewed under one, or a reply in an opened thread.
func (f *biliCommentFeed) find(rpid int64) *bili.Comment {
	for i := range f.items {
		cm := &f.items[i]
		if cm.RPID == rpid {
			return cm
		}
		for j := range cm.PreviewReplies {
			if cm.PreviewReplies[j].RPID == rpid {
				return &cm.PreviewReplies[j]
			}
		}
	}
	for _, th := range f.threads {
		for i := range th.items {
			if th.items[i].RPID == rpid {
				return &th.items[i]
			}
		}
	}
	return nil
}

// biliPlayer manages active 16:9 video playback, multi-P / UGC season
// switching, protobuf danmaku, read-only comments, and related videos.
type biliPlayer struct {
	video   bili.Video
	detail  bili.VideoDetail
	partIdx int

	// Optional Bangumi / PGC season state when playing PGC episodes.
	pgc         *bili.PGCSeason
	pgcSeasonID int64
	pgcWantEPID int64
	pgcEpIdx    int
	partsList   ui.ListState

	detailLoading bool
	detailLoaded  bool
	detailErr     string
	detailGen     int

	pb       bili.Playback
	wantQN   int // 0 = auto (highest available durl in Phase 1)
	pl       players
	loading  bool
	cancel   context.CancelFunc
	loadGen  int
	errMsg   string
	paused   bool
	resume   time.Duration
	lastAt   time.Duration
	seekTo   time.Duration
	seeking  bool
	seekWait seekWait
	finished bool
	dragging bool
	dragAt   float32

	hud            hgStageHUD
	qualityOpen    bool
	speedOpen      bool
	volumeOpen     bool
	dmSettingsOpen bool
	subtitleOpen   bool
	coinOpen       bool

	drawerOpen bool
	drawerW    float32 // the side panel's width as last drawn, which sizes its covers
	drawerInit bool
	drawerTab  int
	descOpen   bool
	footScroll ui.ScrollState // under the stage, where a long 简介 opened scrolls
	epGridMode bool
	epGridInit bool

	// Segmented protobuf danmaku state
	danmaku    []bili.Danmaku
	dm         dmField
	dmLoaded   bool
	dmLoading  bool
	dmGen      int
	dmList     ui.ListState
	dmDraft    string
	dmInputBox ui.Handle
	dmSending  bool

	// AI/CC Subtitles & video chapters (/x/player/wbi/v2)
	infoLoaded        bool
	infoLoading       bool
	infoGen           int
	subtitles         []bili.SubtitleTrack
	needLoginSubtitle bool
	activeSubIdx      int
	subCues           []bili.SubtitleCue
	subLoading        bool
	subGen            int
	chapters          []bili.Chapter

	// Authenticated video & author relations + fav folder modal
	rel         bili.VideoRelation
	relLoaded   bool
	relGen      int
	following   bool
	ownerFans   int64
	followBusy  bool
	likeBusy    bool
	coinBusy    bool
	tripleBusy  bool
	favOpen     bool
	favLoading  bool
	favSaving   bool
	favErr      string
	favFolders  []bili.FavFolder
	favSelected map[int64]bool
	favOrig     map[int64]bool

	// Comments & composer + related videos
	comments       *biliCommentFeed
	cmDraft        string
	cmInputBox     ui.Handle
	cmSending      bool
	cmReplyRoot    int64
	cmReplyParent  int64
	cmReplyToName  string
	cmWantFocus    bool // a reply button asked for the comment input
	related        []bili.Video
	relatedLoaded  bool
	relatedLoading bool
	relatedGen     int
	relatedList    ui.ListState

	// Cloud watch history reporting
	lastReportWall time.Time
	lastReportSec  int64
}

func (bp *biliPlayer) hasCollection() bool {
	if bp == nil {
		return false
	}
	if bp.pgc != nil || bp.pgcSeasonID > 0 || bp.pgcWantEPID > 0 {
		return true
	}
	return len(bp.detail.Pages) > 1 || (bp.detail.Season != nil && len(bp.detail.Season.Episodes) > 1)
}

func (bp *biliPlayer) currentPart() (bili.Page, bool) {
	if bp == nil || bp.partIdx < 0 || bp.partIdx >= len(bp.detail.Pages) {
		return bili.Page{}, false
	}
	return bp.detail.Pages[bp.partIdx], true
}

func (bp *biliPlayer) currentPGCEpisode() (bili.PGCEpisode, bool) {
	if bp == nil || bp.pgc == nil || bp.pgcEpIdx < 0 || bp.pgcEpIdx >= len(bp.pgc.Episodes) {
		return bili.PGCEpisode{}, false
	}
	return bp.pgc.Episodes[bp.pgcEpIdx], true
}

func (bp *biliPlayer) currentCID() int64 {
	if ep, ok := bp.currentPGCEpisode(); ok && ep.CID > 0 {
		return ep.CID
	}
	if pg, ok := bp.currentPart(); ok && pg.CID > 0 {
		return pg.CID
	}
	if bp.detail.CID > 0 {
		return bp.detail.CID
	}
	return bp.video.CID
}

func (bp *biliPlayer) stageKey() string {
	return fmt.Sprintf("%s:%d", bp.video.BVID, bp.currentCID())
}

func (bp *biliPlayer) releasePlayer() {
	if bp == nil {
		return
	}
	if bp.cancel != nil {
		bp.cancel()
		bp.cancel = nil
	}
	bp.loading = false
	bp.loadGen++
	bp.pl.close()
	bp.pl = players{}
	bp.seeking = false
}

func (bp *biliPlayer) isSeeking() bool {
	if bp == nil {
		return false
	}
	if bp.pl.live != nil {
		return bp.pl.live.Seeking()
	}
	if cp, ok := bp.pl.vp.(hgClockPlayer); ok {
		return cp.Seeking()
	}
	return false
}

func (bp *biliPlayer) at() time.Duration {
	if bp == nil {
		return 0
	}
	switch {
	case bp.pl.live != nil:
		if p, ok := bp.pl.vp.(*streamPlayer); ok {
			p.update()
		}
		return bp.pl.live.Position()
	case bp.pl.vp != nil:
		if cp, ok := bp.pl.vp.(hgClockPlayer); ok {
			return cp.Position()
		}
	case bp.pl.dec != nil:
		return time.Duration(bp.pl.dec.done.Load())
	}
	return bp.resume
}

func (bp *biliPlayer) currentPos() time.Duration {
	if bp == nil {
		return 0
	}
	if bp.seeking && bp.isSeeking() {
		return bp.seekTo
	}
	return bp.at()
}

func (bp *biliPlayer) duration() time.Duration {
	if bp == nil {
		return 0
	}
	if bp.pl.vp != nil {
		if sp, ok := bp.pl.vp.(*streamPlayer); ok && sp.engine != nil && sp.engine.Duration() > 0 {
			return sp.engine.Duration()
		}
		if cp, ok := bp.pl.vp.(hgClockPlayer); ok && cp.Duration() > 0 {
			return cp.Duration()
		}
	}
	if bp.pb.Duration > 0 {
		return bp.pb.Duration
	}
	if ep, ok := bp.currentPGCEpisode(); ok && ep.Duration > 0 {
		return ep.Duration
	}
	if pg, ok := bp.currentPart(); ok && pg.Duration > 0 {
		return pg.Duration
	}
	if bp.detail.Duration > 0 {
		return bp.detail.Duration
	}
	return bp.video.Duration
}

func (bp *biliPlayer) ended(at, dur time.Duration) bool {
	if bp == nil || bp.pl.vp == nil || bp.paused || bp.finished {
		return false
	}
	if bp.seeking && bp.isSeeking() {
		return false
	}
	if errors.Is(bp.pl.vp.Err(), io.EOF) {
		return true
	}
	if sp, ok := bp.pl.vp.(*streamPlayer); ok && sp.engine != nil && sp.engine.Ended() {
		return true
	}
	if dur > 2*time.Second && at >= dur-300*time.Millisecond {
		return true
	}
	if dur > 5*time.Second && at+time.Second < bp.lastAt && bp.lastAt > dur-5*time.Second {
		return true
	}
	return false
}

func (bp *biliPlayer) applyVolume(gain float64, muted bool) {
	if bp == nil {
		return
	}
	if bp.pl.live != nil {
		bp.pl.live.SetMuted(muted)
		bp.pl.live.SetLoudnessNorm(loudnessNormNow.Load())
		bp.pl.live.SetVolume(gain)
	}
	if cp, ok := bp.pl.vp.(hgClockPlayer); ok {
		cp.SetMuted(muted)
		cp.SetVolume(gain)
	}
}

func (bp *biliPlayer) applySpeed(speed float64) {
	if bp == nil || speed <= 0 {
		return
	}
	if bp.pl.live != nil {
		bp.pl.live.SetSpeed(speed)
	}
	if cp, ok := bp.pl.vp.(hgClockPlayer); ok {
		cp.SetSpeed(speed)
	}
}

func (bp *biliPlayer) playMedia(gain float64, muted bool) {
	if bp == nil || bp.pl.vp == nil {
		return
	}
	bp.pl.vp.Play()
	bp.applyVolume(gain, muted)
	if bp.pl.live != nil {
		bp.pl.live.Play()
	}
}

func (bp *biliPlayer) pauseMedia() {
	if bp == nil || bp.pl.vp == nil {
		return
	}
	bp.pl.vp.Pause()
	if bp.pl.live != nil {
		bp.pl.live.Pause()
	}
}

// jump is a seek the user asked for: the stage shows when it waits for data.
func (bp *biliPlayer) jump(t time.Duration) {
	bp.seekMedia(t)
	bp.seekWait.start()
}

func (bp *biliPlayer) seekMedia(t time.Duration) {
	if bp == nil {
		return
	}
	if bp.pl.live != nil {
		bp.pl.live.Seek(t)
	}
	if cp, ok := bp.pl.vp.(hgClockPlayer); ok {
		cp.Seek(t)
	}
	bp.seekTo = t
	bp.seeking = true
	bp.lastAt = t
	bp.resume = t
	bp.finished = false
}

func (a *app) biliPlaying() bool {
	if a.mode != modeBili || a.bili == nil {
		return false
	}
	top := a.bili.top()
	return top != nil && top.kind == biliPagePlayer
}

func (a *app) biliApplyVolume(gain float64, muted bool) {
	if a.bili != nil && a.bili.player != nil {
		a.bili.player.applyVolume(gain, muted)
	}
	if a.bili != nil && a.bili.live != nil {
		a.bili.live.applyVolume(gain, muted)
	}
}

func (a *app) biliApplySpeed(speed float64) {
	if a.bili != nil && a.bili.player != nil {
		a.bili.player.applySpeed(speed)
	}
}

// biliOrderedMediaURLs deduplicates primary and backup CDN URLs and prefers
// official bilivideo mirrors ahead of slower/stricter PCDN / MCDN edges.
func biliOrderedMediaURLs(primary string, backups []string) []string {
	var official, other []string
	seen := map[string]bool{}
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		low := strings.ToLower(u)
		isPCDN := strings.Contains(low, "mcdn.bilivideo") ||
			strings.Contains(low, "szbdyd.com") ||
			strings.Contains(low, "mountaintoys.cn") ||
			!strings.Contains(low, "bilivideo.com")
		if !isPCDN {
			official = append(official, u)
		} else {
			other = append(other, u)
		}
	}
	add(primary)
	for _, b := range backups {
		add(b)
	}
	return append(official, other...)
}

// biliOpenVideo pushes or replaces the MyBili player page for v, loads its
// full detail (pages, UGC season, stats), starts playback, and preloads
// danmaku, comments, and related recommendations.
func (a *app) biliOpenVideo(v bili.Video) {
	a.biliOpenVideoAt(v, 0)
}

func (a *app) biliOpenVideoAt(v bili.Video, resume time.Duration) {
	if strings.TrimSpace(v.BVID) == "" {
		return
	}
	b := a.ensureBili()
	a.biliStopPlayer()
	a.biliStopLive()

	bp := &biliPlayer{
		video:        v,
		detail:       bili.VideoDetail{Video: v},
		drawerTab:    biliDrawerTabComments,
		activeSubIdx: -1,
		resume:       max(0, resume),
		comments:     newBiliCommentFeed(v.AID),
	}
	p := &biliPage{
		kind:  biliPagePlayer,
		title: biliFirstNonEmpty(v.Title, v.BVID),
		video: v,
	}
	if top := b.top(); top != nil && top.kind == biliPagePlayer {
		b.stack[len(b.stack)-1] = p
	} else {
		b.stack = append(b.stack, p)
	}
	b.player = bp

	a.biliLoadDetail(bp)
	a.biliLoadRelated(bp)
	a.biliLoadRelations(bp)
	if v.CID > 0 {
		a.biliLoadStream(bp, v.CID, max(0, resume))
		a.biliLoadDanmaku(bp, v.CID, v.Duration)
		a.biliLoadPlayerInfo(bp, v.CID)
	}
	if v.AID > 0 {
		a.biliLoadComments(bp.comments, false)
	}
}

func (a *app) biliLoadDetail(bp *biliPlayer) {
	b := a.bili
	if b == nil || b.svc == nil || bp == nil || bp.video.BVID == "" {
		return
	}
	bp.detailGen++
	bp.detailLoading = true
	bp.detailErr = ""
	gen, bvid, svc := bp.detailGen, bp.video.BVID, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		detail, err := svc.VideoDetail(ctx, bvid)
		cancel()
		a.post(func() {
			if a.bili != b || b.player != bp || bp.detailGen != gen {
				return
			}
			bp.detailLoading = false
			if err != nil {
				bp.detailErr = err.Error()
				return
			}
			bp.detailLoaded = true
			bp.detail = detail
			if detail.Title != "" {
				bp.video.Title = detail.Title
				if top := b.top(); top != nil && top.kind == biliPagePlayer {
					top.title = detail.Title
				}
			}
			if detail.Cover != "" {
				bp.video.Cover = detail.Cover
			}
			if detail.AID > 0 {
				bp.video.AID = detail.AID
			}
			if detail.CID > 0 && bp.video.CID == 0 {
				bp.video.CID = detail.CID
			}
			if detail.Duration > 0 {
				bp.video.Duration = detail.Duration
			}
			if detail.Owner.Name != "" {
				bp.video.Owner = detail.Owner
			}
			bp.video.Stat = detail.Stat
			bp.video.Desc = detail.Desc
			if bp.hasCollection() && bp.drawerTab == biliDrawerTabComments && (bp.comments == nil || len(bp.comments.items) == 0) {
				bp.drawerTab = biliDrawerTabParts
			}
			cid := bp.currentCID()
			if cid > 0 && bp.pl.vp == nil && !bp.loading && bp.errMsg == "" {
				a.biliLoadStream(bp, cid, bp.resume)
			}
			if cid > 0 && !bp.dmLoaded && !bp.dmLoading {
				a.biliLoadDanmaku(bp, cid, bp.duration())
			}
			if cid > 0 && !bp.infoLoaded && !bp.infoLoading {
				a.biliLoadPlayerInfo(bp, cid)
			}
			if detail.Owner.MID > 0 {
				a.biliLoadRelations(bp)
			}
			if bp.video.AID > 0 && (bp.comments == nil || bp.comments.aid != bp.video.AID) {
				bp.comments = newBiliCommentFeed(bp.video.AID)
				a.biliLoadComments(bp.comments, false)
			}
		})
	}()
}

func (a *app) biliPlayPart(idx int) {
	b := a.bili
	if b == nil || b.player == nil {
		return
	}
	bp := b.player
	if idx < 0 || idx >= len(bp.detail.Pages) {
		return
	}
	a.biliReportProgress(bp, bp.currentPos(), true)
	bp.releasePlayer()
	bp.partIdx = idx
	bp.errMsg = ""
	bp.finished = false
	bp.paused = false
	bp.dragging = false
	bp.resume = 0
	bp.lastAt = 0
	bp.lastReportSec = 0
	bp.danmaku = nil
	bp.dm = dmField{}
	bp.dmLoaded = false
	bp.dmLoading = false
	bp.dmGen++
	bp.dmList = ui.ListState{}
	bp.infoLoaded = false
	bp.infoLoading = false
	bp.infoGen++
	bp.subtitles = nil
	bp.needLoginSubtitle = false
	bp.activeSubIdx = -1
	bp.subCues = nil
	bp.subGen++
	bp.chapters = nil
	bp.cmReplyRoot = 0
	bp.cmReplyParent = 0
	bp.cmReplyToName = ""

	pg := bp.detail.Pages[idx]
	a.biliLoadStream(bp, pg.CID, 0)
	a.biliLoadDanmaku(bp, pg.CID, pg.Duration)
	a.biliLoadPlayerInfo(bp, pg.CID)
}

func (a *app) biliStepPart(delta int) {
	if a.bili == nil || a.bili.player == nil || delta == 0 {
		return
	}
	bp := a.bili.player
	if bp.pgc != nil && len(bp.pgc.Episodes) > 1 {
		next := bp.pgcEpIdx + delta
		if next >= 0 && next < len(bp.pgc.Episodes) {
			a.biliPlayPGCEpisode(next)
		}
		return
	}
	if len(bp.detail.Pages) <= 1 {
		return
	}
	next := bp.partIdx + delta
	if next < 0 || next >= len(bp.detail.Pages) {
		return
	}
	a.biliPlayPart(next)
}

func (a *app) biliLoadStream(bp *biliPlayer, cid int64, resume time.Duration) {
	b := a.bili
	if b == nil || b.svc == nil || bp == nil || cid <= 0 {
		return
	}
	var pgcEPID int64
	if ep, ok := bp.currentPGCEpisode(); ok {
		pgcEPID = ep.EPID
	} else if bp.video.BVID == "" {
		return
	}
	if bp.cancel != nil {
		bp.cancel()
		bp.cancel = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	bp.cancel = cancel
	bp.loading = true
	bp.loadGen++
	bp.errMsg = ""

	gen := bp.loadGen
	bvid := bp.video.BVID
	qn := bp.wantQN
	svc := b.svc
	native := a.win != nil && media.NativeAvailable
	openFn := a.openBiliStream
	if openFn == nil {
		openFn = a.openHGStreamDefault
	}

	go func() {
		rctx, rcancel := context.WithTimeout(ctx, biliRequestTimeout)
		var (
			pb  bili.Playback
			err error
		)
		if pgcEPID > 0 {
			pb, err = svc.PGCPlayURL(rctx, pgcEPID, cid, qn)
		} else {
			pb, err = svc.PlayURL(rctx, bvid, cid, qn)
		}
		rcancel()

		var pl players
		if err == nil {
			if pb.DASH != nil {
				dashCandidates := make([]*bili.DASHStream, 0, 1+len(pb.FallbackDASH))
				dashCandidates = append(dashCandidates, pb.DASH)
				dashCandidates = append(dashCandidates, pb.FallbackDASH...)

				var lastErr error
				for i, cand := range dashCandidates {
					if ctx.Err() != nil {
						lastErr = ctx.Err()
						break
					}
					dashSrc := toMediaDASH(cand)
					if dashSrc == nil {
						continue
					}
					dashSrc.Duration = pb.Duration
					opts := media.StreamOptions{
						Headers: pb.MediaHeaders,
						Client:  svc.MediaClient(),
						DASH:    dashSrc,
					}
					attemptCtx := ctx
					var attemptCancel context.CancelFunc
					if i < len(dashCandidates)-1 || pb.DurlURL != "" {
						attemptCtx, attemptCancel = context.WithTimeout(ctx, 12*time.Second)
					}
					p, perr := openFn(attemptCtx, cand.Video.URLs[0], opts, native)
					if attemptCancel != nil {
						attemptCancel()
					}
					if perr == nil {
						pl = p
						pb.DASH = cand
						pb.FallbackDASH = append([]*bili.DASHStream(nil), dashCandidates[i+1:]...)
						pb.Quality = cand.Video.ID
						pb.QualityLabel = bili.QualityLabel(cand.Video.ID)
						pb.URL = cand.Video.URLs[0]
						lastErr = nil
						break
					}
					lastErr = perr
				}
				// Last-resort fallback to single-file durl when DASH fails on all tracks.
				if lastErr != nil && pb.DurlURL != "" && ctx.Err() == nil {
					opts := media.StreamOptions{
						Headers: pb.MediaHeaders,
						Client:  svc.MediaClient(),
					}
					for i, u := range biliOrderedMediaURLs(pb.DurlURL, pb.DurlBackupURLs) {
						if ctx.Err() != nil {
							break
						}
						attemptCtx := ctx
						var attemptCancel context.CancelFunc
						if i == 0 && len(pb.DurlBackupURLs) > 0 {
							attemptCtx, attemptCancel = context.WithTimeout(ctx, 12*time.Second)
						}
						p, perr := openFn(attemptCtx, u, opts, native)
						if attemptCancel != nil {
							attemptCancel()
						}
						if perr == nil {
							pl = p
							pb.DASH = nil
							pb.URL = u
							lastErr = nil
							break
						}
					}
				}
				err = lastErr
			} else {
				candidates := biliOrderedMediaURLs(pb.URL, pb.BackupURLs)
				opts := media.StreamOptions{
					Headers: pb.MediaHeaders,
					Client:  svc.MediaClient(),
				}
				var lastErr error
				for i, u := range candidates {
					if ctx.Err() != nil {
						lastErr = ctx.Err()
						break
					}
					attemptCtx := ctx
					var attemptCancel context.CancelFunc
					if i < len(candidates)-1 {
						attemptCtx, attemptCancel = context.WithTimeout(ctx, 12*time.Second)
					}
					p, perr := openFn(attemptCtx, u, opts, native)
					if attemptCancel != nil {
						attemptCancel()
					}
					if perr == nil {
						pl = p
						lastErr = nil
						break
					}
					lastErr = perr
				}
				err = lastErr
			}
		}

		a.post(func() {
			if a.bili != b || b.player != bp || bp.loadGen != gen || ctx.Err() != nil {
				pl.close()
				cancel()
				return
			}
			bp.loading = false
			bp.cancel = nil
			cancel()
			// Always preserve resolved Playback metadata (AcceptQualities, Quality)
			// even if stream opening fails, so the user can manually switch quality.
			if pb.Quality > 0 || len(pb.AcceptQualities) > 0 {
				bp.pb = pb
			}
			if err != nil {
				pl.close()
				bp.errMsg = err.Error()
				return
			}
			bp.pb = pb
			bp.pl = pl
			bp.errMsg = ""
			bp.finished = false

			startPos := resume
			if dur := bp.duration(); dur > 2*time.Second && startPos >= dur-time.Second {
				startPos = 0
			}
			speed := a.speed
			if speed <= 0 {
				speed = 1
			}
			bp.applySpeed(speed)
			if startPos > 0 {
				bp.seekMedia(startPos)
			} else {
				bp.lastAt = 0
				bp.resume = 0
			}
			volumeNow.Store(a.loudness())
			bp.paused = false
			bp.playMedia(a.loudness(), a.muted)
		})
	}()
}

func (a *app) biliEnsurePlayerResumed() {
	b := a.bili
	if b == nil || b.player == nil {
		return
	}
	bp := b.player
	if bp.pl.vp != nil || bp.loading || bp.detailLoading || bp.errMsg != "" || bp.finished {
		return
	}
	if cid := bp.currentCID(); cid > 0 {
		a.biliLoadStream(bp, cid, bp.resume)
	}
}

// biliHidePlayer stops the player's media while a page opens over it and
// keeps the rest (its video, comments and where it was) for the way back,
// where biliEnsurePlayerResumed picks the stream up again.
func (a *app) biliHidePlayer() {
	if a.bili == nil || a.bili.player == nil {
		return
	}
	bp := a.bili.player
	if bp.pl.vp != nil && !bp.finished {
		bp.resume = bp.currentPos()
		a.biliReportProgress(bp, bp.resume, true)
	}
	bp.releasePlayer()
	a.mainVideo.hide()
	a.mainVideo.player = nil
	if a.theater || a.fullScreen() {
		a.setFullScreen(false)
	}
}

func (a *app) biliStopPlayer() {
	if a.bili != nil && a.bili.player != nil {
		bp := a.bili.player
		a.biliReportProgress(bp, bp.currentPos(), true)
		bp.releasePlayer()
		bp.detailGen++
		bp.dmGen++
		bp.infoGen++
		bp.subGen++
		bp.relGen++
		bp.relatedGen++
		a.bili.player = nil
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
	if a.theater || a.fullScreen() {
		a.setFullScreen(false)
	}
}

func (a *app) biliTogglePlay() {
	if a.bili == nil || a.bili.player == nil {
		return
	}
	bp := a.bili.player
	if bp.pl.vp == nil {
		return
	}
	if bp.finished {
		bp.finished = false
		bp.jump(0)
		bp.paused = false
		bp.playMedia(a.loudness(), a.muted)
		return
	}
	bp.paused = !bp.paused
	if bp.paused {
		a.biliReportProgress(bp, bp.currentPos(), true)
		bp.pauseMedia()
	} else {
		volumeNow.Store(a.loudness())
		bp.playMedia(a.loudness(), a.muted)
	}
}

func (a *app) biliSeek(bp *biliPlayer, target time.Duration) {
	if bp == nil || bp.pl.vp == nil {
		return
	}
	dur := bp.duration()
	if dur > time.Second {
		target = max(0, min(target, dur-time.Second))
	} else {
		target = max(0, target)
	}
	bp.jump(target)
	bp.dm = dmField{}
}

func (a *app) biliSeekRelative(delta time.Duration) {
	if a.bili == nil || a.bili.player == nil {
		return
	}
	bp := a.bili.player
	if bp.pl.vp == nil {
		return
	}
	a.biliSeek(bp, bp.currentPos()+delta)
}

func (a *app) biliSetQuality(qn int, label string) {
	if a.bili == nil || a.bili.player == nil {
		return
	}
	bp := a.bili.player
	if bp.wantQN == qn && bp.pb.Quality == qn {
		return
	}
	bp.wantQN = qn
	pos := bp.currentPos()
	bp.releasePlayer()
	a.toast = "清晰度：" + label
	a.biliLoadStream(bp, bp.currentCID(), pos)
}

func (a *app) biliLoadDanmaku(bp *biliPlayer, cid int64, dur time.Duration) {
	b := a.bili
	if b == nil || b.svc == nil || bp == nil || cid <= 0 || bp.dmLoading {
		return
	}
	bp.dmLoading = true
	bp.dmGen++
	gen, svc := bp.dmGen, b.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		items, err := svc.Danmaku(ctx, cid, dur)
		cancel()
		a.post(func() {
			if a.bili != b || b.player != bp || bp.dmGen != gen {
				return
			}
			bp.dmLoading = false
			bp.dmLoaded = true
			if err == nil {
				bp.danmaku = items
			}
		})
	}()
}

func (a *app) biliLoadComments(f *biliCommentFeed, reset bool) {
	b := a.bili
	if b == nil || b.svc == nil || f == nil || f.aid <= 0 {
		return
	}
	if reset {
		f.reset(f.aid, f.sortMode)
	}
	if f.loading || (!reset && f.loaded && !f.hasMore) {
		return
	}
	f.loading = true
	f.err = ""
	gen, aid, offset, sortMode, svc := f.gen, f.aid, f.offset, f.sortMode, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		page, err := svc.Comments(ctx, aid, offset, sortMode)
		cancel()
		a.post(func() {
			if a.bili != b || f.gen != gen {
				return
			}
			f.loading = false
			if err != nil {
				f.err = err.Error()
				return
			}
			f.loaded = true
			f.err = ""
			f.appendUnique(page.Items)
			f.offset = page.NextOffset
			f.hasMore = page.HasMore
			f.guestLimited = page.GuestLimited
			if page.Total > f.total {
				f.total = page.Total
			}
		})
	}()
}

func (a *app) biliToggleReplyThread(f *biliCommentFeed, rootRPID int64) {
	if f == nil || rootRPID <= 0 {
		return
	}
	th := f.threads[rootRPID]
	if th == nil {
		th = &biliReplyThread{seen: map[int64]bool{}, page: 1, hasMore: true}
		f.threads[rootRPID] = th
	}
	th.open = !th.open
	if th.open && !th.loaded && !th.loading {
		a.biliLoadReplies(f, rootRPID, th)
	}
}

func (a *app) biliLoadReplies(f *biliCommentFeed, rootRPID int64, th *biliReplyThread) {
	b := a.bili
	if b == nil || b.svc == nil || f == nil || th == nil || th.loading || (th.loaded && !th.hasMore) {
		return
	}
	th.loading = true
	th.err = ""
	gen, aid, reqPage, svc := th.gen, f.aid, max(1, th.page), b.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		page, err := svc.Replies(ctx, aid, rootRPID, reqPage)
		cancel()
		a.post(func() {
			if a.bili != b || th.gen != gen {
				return
			}
			th.loading = false
			if err != nil {
				th.err = err.Error()
				return
			}
			th.loaded = true
			th.appendUnique(page.Items)
			th.page = reqPage + 1
			th.hasMore = page.HasMore
		})
	}()
}

func (a *app) biliLoadRelated(bp *biliPlayer) {
	b := a.bili
	if b == nil || b.svc == nil || bp == nil || bp.video.BVID == "" || bp.relatedLoading {
		return
	}
	bp.relatedLoading = true
	bp.relatedGen++
	gen, bvid, svc := bp.relatedGen, bp.video.BVID, b.svc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		items, err := svc.Related(ctx, bvid)
		cancel()
		a.post(func() {
			if a.bili != b || b.player != bp || bp.relatedGen != gen {
				return
			}
			bp.relatedLoading = false
			bp.relatedLoaded = true
			if err == nil {
				bp.related = items
			}
		})
	}()
}

func (a *app) biliTick(bp *biliPlayer, at, dur time.Duration) {
	b := a.bili
	if b == nil || bp == nil || bp.pl.vp == nil {
		return
	}
	// Automatic mid-stream fallback if AVPlayer/Media Foundation rejects the
	// active DASH track (e.g. CoreMedia -12927 after WaitReady) while a safer
	// fallback track or durl remains available.
	if verr := bp.pl.vp.Err(); verr != nil && !errors.Is(verr, io.EOF) && !bp.loading {
		if len(bp.pb.FallbackDASH) > 0 || (bp.pb.DASH != nil && bp.pb.DurlURL != "") {
			a.biliTryFallbackDASH(bp)
			return
		}
	}
	if bp.seeking {
		if bp.isSeeking() {
			return
		}
		bp.seeking = false
		bp.lastAt = at
		return
	}
	if bp.paused || bp.finished {
		return
	}
	if bp.ended(at, dur) {
		bp.finished = true
		if bp.pgc != nil && bp.pgcEpIdx+1 < len(bp.pgc.Episodes) {
			nextIdx := bp.pgcEpIdx + 1
			a.post(func() {
				if a.bili == b && b.player == bp && bp.pgcEpIdx+1 == nextIdx {
					a.biliPlayPGCEpisode(nextIdx)
				}
			})
		} else if bp.partIdx+1 < len(bp.detail.Pages) {
			nextIdx := bp.partIdx + 1
			a.post(func() {
				if a.bili == b && b.player == bp && bp.partIdx+1 == nextIdx {
					a.biliPlayPart(nextIdx)
				}
			})
		} else {
			bp.paused = true
			bp.pauseMedia()
		}
		return
	}
	bp.lastAt = at
	bp.resume = at
	a.biliReportProgress(bp, at, false)
}

func (a *app) biliTryFallbackDASH(bp *biliPlayer) {
	b := a.bili
	if b == nil || b.svc == nil || bp == nil || bp.loading {
		return
	}
	nextPB := bp.pb
	var (
		cand    *bili.DASHStream
		useDurl bool
	)
	if len(nextPB.FallbackDASH) > 0 {
		cand = nextPB.FallbackDASH[0]
		nextPB.FallbackDASH = append([]*bili.DASHStream(nil), nextPB.FallbackDASH[1:]...)
		nextPB.DASH = cand
		nextPB.Quality = cand.Video.ID
		nextPB.QualityLabel = bili.QualityLabel(cand.Video.ID)
		if len(cand.Video.URLs) > 0 {
			nextPB.URL = cand.Video.URLs[0]
		}
	} else if nextPB.DurlURL != "" {
		useDurl = true
		nextPB.DASH = nil
		nextPB.URL = nextPB.DurlURL
		nextPB.BackupURLs = append([]string(nil), nextPB.DurlBackupURLs...)
		nextPB.DurlURL = ""
	} else {
		return
	}

	resume := bp.resume
	bp.releasePlayer()
	ctx, cancel := context.WithCancel(context.Background())
	bp.cancel = cancel
	bp.loading = true
	bp.errMsg = ""
	bp.pb = nextPB
	gen := bp.loadGen
	svc := b.svc
	native := a.win != nil && media.NativeAvailable
	openFn := a.openBiliStream
	if openFn == nil {
		openFn = a.openHGStreamDefault
	}

	go func() {
		opts := media.StreamOptions{
			Headers: nextPB.MediaHeaders,
			Client:  svc.MediaClient(),
		}
		targetURL := nextPB.URL
		if !useDurl {
			if ds := toMediaDASH(cand); ds != nil {
				ds.Duration = nextPB.Duration
				opts.DASH = ds
			}
		}
		pl, err := openFn(ctx, targetURL, opts, native)
		a.post(func() {
			if a.bili != b || b.player != bp || bp.loadGen != gen || ctx.Err() != nil {
				pl.close()
				cancel()
				return
			}
			bp.loading = false
			bp.cancel = nil
			cancel()
			if err != nil {
				pl.close()
				if len(bp.pb.FallbackDASH) > 0 || (bp.pb.DASH != nil && bp.pb.DurlURL != "") {
					a.biliTryFallbackDASH(bp)
					return
				}
				bp.errMsg = err.Error()
				return
			}
			bp.pl = pl
			bp.errMsg = ""
			bp.finished = false
			speed := a.speed
			if speed <= 0 {
				speed = 1
			}
			bp.applySpeed(speed)
			if resume > 0 {
				bp.seekMedia(resume)
			}
			volumeNow.Store(a.loudness())
			bp.paused = false
			bp.playMedia(a.loudness(), a.muted)
		})
	}()
}

// --- Classic bilibili.com Two-Column Watch Page ---

func (a *app) biliPlayerView(c *ui.Context, b *biliApp, p *biliPage) {
	bp := b.player
	if bp == nil {
		bp = &biliPlayer{
			video:        p.video,
			detail:       bili.VideoDetail{Video: p.video},
			drawerTab:    biliDrawerTabComments,
			activeSubIdx: -1,
			comments:     newBiliCommentFeed(p.video.AID),
		}
		b.player = bp
	}
	winW, winH := c.Size()
	if !bp.drawerInit {
		bp.drawerOpen = winW >= biliDrawerDefaultMinW
		bp.drawerInit = true
	}

	if a.theater {
		row := ui.Row(c.Key("bili-player-row")).Grow(1).AlignItems(ui.Stretch)
		row.Children(func() {
			a.biliStage(c, b, bp, false)
			if bp.drawerOpen {
				a.theaterSide(c, "bili-theater-drawer", sideW(winW), func() { a.biliDrawer(c, b, bp, sideW(winW)) })
			}
		})
		return
	}

	inset := biliPageInset(winW)

	ui.Row(c.Key("bili-player-row")).Grow(1).MinHeight(0).Padding(6, inset, 16, inset).Gap(18).AlignItems(ui.Stretch).Children(func() {
		// Left Main Watch Column: Title+Stats -> 16:9 Stage -> Danmaku Bar -> Action Bar + Synopsis
		ui.Column(c.Key("bili-watch-main")).Grow(1).MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			a.biliWatchHeader(c, bp)
			a.biliStage(c, b, bp, true)
			a.biliDanmakuSendBar(c, bp)
			a.biliWatchToolbarAndDesc(c, bp, winH)
		})

		// Right Sidebar Column: UP Card / Bangumi Card -> 选集 / 评论 / 相关推荐 / 弹幕
		if bp.drawerOpen {
			a.biliDrawer(c, b, bp, sideW(winW))
		}
	})
}

func (a *app) biliWatchHeader(c *ui.Context, bp *biliPlayer) {
	ui.Column(c.Key("bili-watch-head")).Padding(0, 2, 10, 2).Gap(5).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, biliFirstNonEmpty(bp.video.Title, bp.video.BVID)).FontSize(18.5).FontWeight(700).
				TextColor(pal.strong).SingleLine().Grow(1).Shrink(1).MinWidth(0)
			if ep, ok := bp.currentPGCEpisode(); ok {
				ui.Row(c).Height(22).PaddingX(8).Radius(6).AlignItems(ui.Center).Background(pal.accent.Alpha(0.14)).Children(func() {
					ui.Text(c, pgcEpisodeLabel(ep)).FontSize(11.5).FontWeight(600).TextColor(pal.accent).SingleLine().MaxWidth(240)
				})
			} else if pg, ok := bp.currentPart(); ok && len(bp.detail.Pages) > 1 {
				ui.Row(c).Height(22).PaddingX(8).Radius(6).AlignItems(ui.Center).Background(pal.pillBg).Children(func() {
					ui.Text(c, fmt.Sprintf("P%d %s", pg.Index, pg.Part)).FontSize(11.5).FontWeight(500).TextColor(pal.muted).SingleLine().MaxWidth(220)
				})
			}
		})
		ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
			if bp.pgc != nil {
				if bp.pgc.Score != "" {
					ui.Text(c, "★ "+bp.pgc.Score+"分").FontSize(12).FontWeight(600).TextColor(ui.Hex("#ff9f43")).SingleLine()
				}
				if bp.pgc.IndexShow != "" {
					ui.Text(c, bp.pgc.IndexShow).FontSize(12).TextColor(pal.faint).SingleLine()
				}
				if bp.pgc.Areas != "" {
					ui.Text(c, bp.pgc.Areas).FontSize(12).TextColor(pal.faint).SingleLine()
				}
				if len(bp.danmaku) > 0 {
					ui.Text(c, fmt.Sprintf("弹幕 %d", len(bp.danmaku))).FontSize(12).TextColor(pal.faint).SingleLine()
				}
			} else {
				if bp.video.Stat.View > 0 {
					ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconPlay).Size(10, 10).TextColor(pal.faint)
						ui.Text(c, biliCount(bp.video.Stat.View)).FontSize(12).TextColor(pal.faint).SingleLine()
					})
				}
				if bp.video.Stat.Danmaku > 0 || len(bp.danmaku) > 0 {
					dmN := bp.video.Stat.Danmaku
					if dmN == 0 {
						dmN = int64(len(bp.danmaku))
					}
					ui.Text(c, "弹幕 "+biliCount(dmN)).FontSize(12).TextColor(pal.faint).SingleLine()
				}
				if !bp.video.PubDate.IsZero() {
					ui.Text(c, bp.video.PubDate.Format("2006-01-02 15:04")).FontSize(12).TextColor(pal.faint).SingleLine()
				}
				if bp.video.TName != "" {
					ui.Row(c).Height(19).PaddingX(7).Radius(4).AlignItems(ui.Center).Background(pal.pillBg).Children(func() {
						ui.Text(c, bp.video.TName).FontSize(11).TextColor(pal.muted).SingleLine()
					})
				}
			}
		})
	})
}

// biliDanmakuSendBar renders bilibili.com's iconic player footer bar glued
// directly below the 16:9 video player (loaded count, toggle, settings, input).
func (a *app) biliDanmakuSendBar(c *ui.Context, bp *biliPlayer) {
	ui.Row(c.Key("bili-dm-footer")).Height(46).Padding(0, 12, 0, 14).Gap(10).AlignItems(ui.Center).
		Radius(0, 0, 8, 8).Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
		dmStat := fmt.Sprintf("已装填 %d 条弹幕", len(bp.danmaku))
		if bp.dmLoading {
			dmStat = "正在装填弹幕…"
		}
		ui.Text(c, dmStat).FontSize(12).TextColor(pal.muted).SingleLine().Shrink(0)

		ui.Box(c).Width(1).Height(16).Background(pal.hairline)

		// Danmaku on/off toggle
		on := !a.dmOff
		dmToggle := ui.ButtonBase(c.Key("bili-bar-dm-toggle")).Height(26).PaddingX(8).Radius(6).Center().FocusRing(false).Label("弹幕开关")
		if on {
			dmToggle.Background(pal.accent.Alpha(0.14)).Border(1, pal.accent.Alpha(0.35))
		} else {
			dmToggle.Background(onOff(dmToggle.Hovered(), pal.hover, pal.pillBg)).Border(1, pal.hairline)
		}
		dmToggle.Children(func() {
			ui.Text(c, onOff(on, "弹 开", "弹 关")).FontSize(11.5).FontWeight(600).
				TextColor(onOff(on, pal.accent, pal.muted)).SingleLine()
		})
		if dmToggle.Clicked() {
			a.dmOff = !a.dmOff
			if !a.dmOff && !bp.dmLoaded && !bp.dmLoading {
				a.biliLoadDanmaku(bp, bp.currentCID(), bp.duration())
			}
		}

		// Pill danmaku input + Bilibili pink send button
		ui.Row(c.Key("bili-bar-dm-input-wrap")).Grow(1).MinWidth(140).Height(32).Radius(6).Clip().
			Background(pal.searchTint).Border(1, pal.searchBorder).AlignItems(ui.Center).Children(func() {
			in := ui.TextInputBase(c.Key("bili-dm-input"), &bp.dmDraft).Bind(&bp.dmInputBox).Grow(1).MinWidth(0).
				Padding(0, 8, 0, 10).Placeholder("发一条友善的弹幕见证当下…").FontSize(12.5).Label("弹幕输入框")
			if in.Submitted() {
				a.biliSendDanmaku(bp)
			}
			disabled := bp.dmSending || strings.TrimSpace(bp.dmDraft) == ""
			sendBtn := ui.ButtonBase(c.Key("bili-dm-send")).Height(32).PaddingX(16).Center().
				FocusRing(false).Disabled(disabled).Label("发送弹幕")
			if disabled {
				sendBtn.Background(pal.accent.Alpha(0.45))
			} else {
				sendBtn.Background(onOff(sendBtn.Hovered(), pal.accent.Alpha(0.88), pal.accent))
			}
			sendBtn.Children(func() {
				ui.Text(c, onOff(bp.dmSending, "…", "发送")).FontSize(12.5).FontWeight(600).TextColor(white).SingleLine()
			})
			if sendBtn.Clicked() {
				a.biliSendDanmaku(bp)
			}
		})
	})
}

// biliWatchToolbarAndDesc reads under the danmaku bar: what the video is
// about first, then what to do with it. A long description, opened, scrolls
// in the room watchFootMaxHeight leaves.
func (a *app) biliWatchToolbarAndDesc(c *ui.Context, bp *biliPlayer, winH float32) {
	ui.Scroll(c.Key("bili-watch-foot:"+bp.video.BVID)).MaxHeight(watchFootMaxHeight(winH, bp.descOpen)).Shrink(0).FillWidth().
		AlignItems(ui.Stretch).Padding(16, 2, 0, 2).Gap(14).TrackScroll(&bp.footScroll).Children(func() {
		if desc := strings.TrimSpace(bp.video.Desc); desc != "" {
			btn := ui.ButtonBase(c.Key("bili-desc-toggle")).Column().FillWidth().AlignItems(ui.Stretch).FocusRing(false).Label("简介")
			btn.Children(func() {
				lines := onOff(bp.descOpen, 0, 2)
				if biliLinkPattern.MatchString(desc) { // its links open where they point, as a comment's
					a.biliCommentRuns(c, nil, bili.Comment{Content: desc}, 13, lines)
					return
				}
				ui.Text(c, desc).FontSize(13).TextColor(onOff(btn.Hovered(), pal.text, pal.muted)).MaxLines(lines)
			})
			if btn.Clicked() {
				bp.descOpen = !bp.descOpen
				bp.footScroll.Y = 0
			}
		}
		ui.Row(c.Key("bili-watch-actions")).Gap(10).AlignItems(ui.Center).Children(func() {
			if bp.pgc == nil || (bp.video.AID > 0 && strings.HasPrefix(bp.video.BVID, "BV")) {
				a.biliDrawerActionBar(c, bp)
			}
			ui.Spacer(c)
			if !bp.drawerOpen && openSideButton(c, "bili-open-sidebar") {
				bp.drawerOpen = true
			}
		})
	})
}

// openSideButton opens a player's side panel once closed, at the end of the
// buttons under the video.
func openSideButton(c *ui.Context, key string) bool {
	sb := ui.ButtonBase(c.Key(key)).Height(30).PaddingX(10).Radius(6).Center().FocusRing(false).Label("展开侧栏")
	sb.Background(onOff(sb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder).Children(func() {
		ui.Text(c, "展开侧栏").FontSize(12).FontWeight(500).TextColor(pal.text).SingleLine()
	})
	return sb.Clicked()
}

func (a *app) biliStage(c *ui.Context, b *biliApp, bp *biliPlayer, attachFooter bool) {
	radius := float32(8)
	if a.theater && !bp.drawerOpen {
		radius = 0
	}
	box := ui.Box(c.Key("bili-stage")).Grow(1).MinHeight(240).Clip().Background(ui.RGB(0, 0, 0))
	if attachFooter && !a.theater {
		box.Radius(8, 8, 0, 0)
	} else {
		box.Radius(radius)
	}
	if nativePlayer(bp.pl.vp) {
		box.Background(ui.Color{})
	}

	box.Children(func() {
		picture := ui.Box(c.Key("bili-picture")).Absolute().Top(0).Left(0).Right(0).Bottom(0).HandleInput(func(ev ui.InputEvent) bool {
			switch {
			case ev.Kind == ui.InputPointerDown && ev.Button == 0:
				return true
			case ev.Kind == ui.InputPointerUp && !ev.Canceled && ev.Button == 0:
				a.biliTogglePlay()
				return true
			}
			return false
		})

		bounds := box.Bounds()
		now := c.Now()
		px, py, over := box.PointerPosition()
		overBar := over && bounds.H > 0 && py >= bounds.H-72
		overOverlay := over && !a.clear && bp.hud.overlayHovered
		pinned := bp.paused || bp.dragging || bp.loading || bp.errMsg != "" ||
			bp.qualityOpen || bp.speedOpen || bp.volumeOpen || bp.dmSettingsOpen || bp.subtitleOpen || bp.coinOpen || bp.favOpen || overBar || overOverlay
		wantControls, hideIn := bp.hud.want(bp.stageKey(), now, px, py, over, pinned)
		if hideIn > 0 {
			c.After(hideIn)
		}
		alpha := box.AnimateTo("bili-controls-alpha", onOff(wantControls, float32(1), float32(0)), ui.Animation{Duration: 200 * time.Millisecond})
		if !wantControls {
			box.Cursor(ui.CursorNone)
			picture.Cursor(ui.CursorNone)
		}

		picture.Children(func() {
			if bp.pl.vp != nil {
				a.mainVideo.video(c, bp.pl.vp, false, ui.Element{}, radius).Fill().Fit(ui.Contain)
			}
			if !videoPictureReady(bp.pl.vp) && b != nil && b.img != nil && bp.video.Cover != "" {
				ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGB(0, 0, 0)).PassThrough().Children(func() {
					if bmp := b.img.get(bili.ResizeImageURL(bp.video.Cover, 960, 540)); bmp != nil {
						ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Contain).PassThrough()
					}
				})
			}
			if bp.paused && bp.pl.vp != nil && bp.errMsg == "" {
				ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().Children(func() {
					ui.Icon(c, iconPlay).Size(60, 60).TextColor(white).Opacity(0.85)
				})
			}
		})

		at := bp.at()
		dur := bp.duration()
		a.biliTick(bp, at, dur)

		if !a.clear {
			top, height := biliPictureBand(bp.pl.vp, bounds)
			ui.Box(c.Key("bili-danmaku-band")).Absolute().Top(top).Left(0).Right(0).Height(height).PassThrough().Children(func() {
				a.danmakuLayer(c, "bili-danmaku-layer", !bp.paused, func(w, h float32, late time.Duration, pt dmPointer) ([]dmFlying, time.Duration) {
					if overBar || bp.hud.overlayHovered {
						pt = dmPointer{}
					}
					t := bp.at() - time.Duration(float64(late)*a.playSpeed())
					flying, next := flyDanmakuArea(a, &bp.dm, bp.danmaku, func(d bili.Danmaku) dy.Danmaku {
						return dy.Danmaku{At: d.At, Text: d.Text}
					}, t, w, h, pt)
					if next > 0 {
						next = time.Duration(float64(next) / a.playSpeed())
					}
					return flying, next
				})
			})
		}
		if bp.pl.vp != nil && !bp.paused {
			c.After(500 * time.Millisecond)
		}

		a.biliStageStatusOverlay(c, bp)
		a.biliSubtitleOverlay(c, bp, at, wantControls)

		// 网页全屏 draws no top bar: the stage's top edge moves the window,
		// as the title strip over it does when it shows.
		if a.theater && !a.fullScreen() {
			ui.Box(c.Key("bili-theater-drag")).Absolute().Top(0).Left(0).Right(0).Height(theaterDragH).DragWindow()
		}
		overlayHovered := false
		if !a.clear && (a.theater || a.fullScreen()) {
			overlayHovered = a.biliStageTopOverlay(c, bp, alpha, wantControls)
		}
		bp.hud.overlayHovered = overlayHovered
		if overOverlay && !overlayHovered {
			c.After(controlsHideAfter)
		}

		a.biliControls(c, bp, at, dur, bounds.W, alpha, wantControls)
	})
}

// biliPictureBand is the rows of a stage the video's picture takes, fitted
// whole: a stage taller than the video, as in 网页全屏, has black bars above
// and below it, which bullet comments stay out of. They keep the stage's
// width, so a portrait video's comments still cross it.
func biliPictureBand(vp videoPlayer, stage ui.Rect) (top, height float32) {
	if vp == nil {
		return 0, stage.H
	}
	vw, vh := vp.Size()
	if vw <= 0 || vh <= 0 || stage.W <= 0 || stage.H <= 0 {
		return 0, stage.H
	}
	h := stage.W * float32(vh) / float32(vw)
	if h >= stage.H {
		return 0, stage.H
	}
	return (stage.H - h) / 2, h
}

func (a *app) biliStageTopOverlay(c *ui.Context, bp *biliPlayer, alpha float32, active bool) bool {
	if alpha <= 0.01 && !active {
		return false
	}
	padL, padR := a.windowButtonsInset(c, 16)
	row := ui.Row(c.Key("bili-stage-top")).Absolute().Top(0).Left(0).Right(0).Padding(14, padR, 28, padL).Gap(10).
		AlignItems(ui.Center).Opacity(alpha).
		Gradient(ui.RGBA(0, 0, 0, 0.56), ui.RGBA(0, 0, 0, 0), 180)
	if !active {
		row.PassThrough()
	} else if a.theater && !a.fullScreen() {
		row.DragWindow()
	}
	hovered := false
	row.Children(func() {
		if a.theater {
			back := iconButton(c.Key("bili-theater-back"), iconBack, 18, white, "退出网页全屏")
			if back.Hovered() {
				hovered = true
			}
			if back.Clicked() {
				a.setFullScreen(false)
			}
		}
		ui.Text(c, biliFirstNonEmpty(bp.video.Title, bp.video.BVID)).FontSize(15).FontWeight(700).TextColor(white).SingleLine().Shrink(1).MinWidth(0)
		if ep, ok := bp.currentPGCEpisode(); ok {
			ui.Row(c).Height(24).PaddingX(9).Radius(12).AlignItems(ui.Center).Background(ui.RGBA(255, 255, 255, 0.16)).Children(func() {
				ui.Text(c, pgcEpisodeLabel(ep)).FontSize(12).FontWeight(600).TextColor(white).SingleLine().MaxWidth(240)
			})
		} else if pg, ok := bp.currentPart(); ok && len(bp.detail.Pages) > 1 {
			label := fmt.Sprintf("P%d %s", pg.Index, pg.Part)
			ui.Row(c).Height(24).PaddingX(9).Radius(12).AlignItems(ui.Center).Background(ui.RGBA(255, 255, 255, 0.16)).Children(func() {
				ui.Text(c, label).FontSize(12).FontWeight(600).TextColor(white).SingleLine().MaxWidth(220)
			})
		}
	})
	return hovered
}

func (a *app) biliStageStatusOverlay(c *ui.Context, bp *biliPlayer) {
	errMsg := bp.errMsg
	if errMsg == "" && bp.pl.vp != nil && bp.pl.vp.Err() != nil && !errors.Is(bp.pl.vp.Err(), io.EOF) {
		errMsg = bp.pl.vp.Err().Error()
	}
	if errMsg == "" && bp.detailErr != "" && bp.pl.vp == nil && !bp.loading {
		errMsg = bp.detailErr
	}
	if errMsg != "" {
		ui.Column(c.Key("bili-player-err")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().Padding(24).Children(func() {
			a.biliErrorBanner(c, "player", errMsg, func() {
				bp.errMsg = ""
				if cid := bp.currentCID(); cid > 0 {
					a.biliLoadStream(bp, cid, bp.resume)
				} else if bp.pgcSeasonID > 0 || bp.pgcWantEPID > 0 {
					a.biliLoadPGCDetail(bp)
				} else {
					a.biliLoadDetail(bp)
				}
			})
		})
		return
	}
	if bp.seekWait.spinning(c, bp.pl.vp != nil && !bp.paused && !bp.finished, bp.currentPos()) {
		seekSpinner(c, "bili-seek-wait")
	}
	if bp.loading || (bp.detailLoading && bp.pl.vp == nil) {
		ui.Column(c.Key("bili-player-loading")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().Children(func() {
			ui.Row(c).Padding(10, 16).Radius(10).Background(ui.RGBA(0, 0, 0, 0.62)).PassThrough().Children(func() {
				ui.Text(c, "正在解析 B 站播放流…").FontSize(13).TextColor(white).PassThrough()
			})
		})
	}
}

func (a *app) biliControls(c *ui.Context, bp *biliPlayer, at, dur time.Duration, w, alpha float32, active bool) {
	if alpha <= 0.01 && !active {
		return
	}
	hasMulti := len(bp.detail.Pages) > 1 || (bp.pgc != nil && len(bp.pgc.Episodes) > 1)
	hasSubs := len(bp.subtitles) > 0 || bp.needLoginSubtitle
	show := fitBar(w-a.fitWidth(c, bp.pl.vp, w), biliBarBase, []float32{
		biliBarNav: onOff(hasMulti, float32(70), 0), biliBarDrawer: 61, biliBarDanmaku: 36, biliBarQuality: 82,
		biliBarSpeed: 49, biliBarSubtitle: onOff(hasSubs, float32(49), 0), biliBarDanmakuSet: 34, biliBarClear: 73,
	})
	col := ui.Column(c.Key("bili-controls")).Absolute().Left(0).Right(0).Bottom(0).
		Opacity(alpha).Translate(0, (1-alpha)*8).
		Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.65), 180)
	if !active {
		col.PassThrough()
	}
	col.Children(func() {
		a.biliProgress(c, bp, at, dur)
		ui.Row(c).Height(44).PaddingX(10).Gap(4).AlignItems(ui.Center).Children(func() {
			icon, label := iconPause, "暂停"
			if bp.paused {
				icon, label = iconPlay, "播放"
			}
			if iconButton(c.Key("bili-toggle"), icon, 16, white, label).Clicked() {
				a.biliTogglePlay()
			}
			if hasMulti && show[biliBarNav] {
				curIdx, total := bp.partIdx, len(bp.detail.Pages)
				if bp.pgc != nil && len(bp.pgc.Episodes) > 1 {
					curIdx, total = bp.pgcEpIdx, len(bp.pgc.Episodes)
				}
				prev := iconButton(c.Key("bili-prev-p"), iconBack, 15, onOff(curIdx > 0, white, vid.faint), "上一集")
				if curIdx <= 0 {
					prev.Disabled(true)
				} else if prev.Clicked() {
					a.biliStepPart(-1)
				}
				next := iconButton(c.Key("bili-next-p"), iconNext, 15, onOff(curIdx+1 < total, white, vid.faint), "下一集")
				if curIdx+1 >= total {
					next.Disabled(true)
				} else if next.Clicked() {
					a.biliStepPart(1)
				}
			}

			shown := at
			if bp.dragging {
				shown = time.Duration(float64(dur) * float64(bp.dragAt))
			}
			ui.Text(c, biliClock(shown)+" / "+biliClock(dur)).FontSize(12).FontWeight(500).TextColor(ui.RGBA(255, 255, 255, 0.85)).Margin(0, 6, 0, 4).SingleLine()

			if show[biliBarDanmaku] && chip(c.Key("bili-dm"), "弹", !a.dmOff).Label(onOff(a.dmOff, "开启弹幕", "关闭弹幕")).Clicked() {
				a.dmOff = !a.dmOff
				if !a.dmOff && !bp.dmLoaded && !bp.dmLoading {
					a.biliLoadDanmaku(bp, bp.currentCID(), dur)
				}
			}
			if show[biliBarDanmakuSet] {
				a.danmakuSettingsButton(c, "bili-dm-set", &bp.dmSettingsOpen, func() {
					bp.qualityOpen, bp.speedOpen, bp.volumeOpen, bp.subtitleOpen, bp.coinOpen = false, false, false, false, false
				})
			}

			ui.Box(c).Grow(1)

			if show[biliBarClear] && toggleChip(c.Key("bili-clear"), "清屏", a.clear).Clicked() {
				a.clear = !a.clear
			}
			if show[biliBarSubtitle] {
				a.biliSubtitleMenu(c, bp)
			}
			if show[biliBarQuality] {
				a.biliQualityMenu(c, bp)
			}
			if show[biliBarSpeed] {
				a.biliSpeedMenu(c, bp)
			}
			a.biliVolumeButton(c, bp)
			a.fitButton(c, "bili-fit", bp.pl.vp, w)

			if iconButton(c.Key("bili-theater"), onOff(a.theater && !a.fullScreen(), iconUnfill, iconFillWindow), 16, white, onOff(a.theater && !a.fullScreen(), "退出网页全屏", "网页全屏")).Clicked() {
				a.toggleTheater()
			}
			full := a.fullScreen()
			if iconButton(c.Key("bili-full"), onOff(full, iconShrink, iconExpand), 16, white, onOff(full, "退出全屏", "全屏")).Clicked() {
				a.toggleFullScreen()
			}
			if show[biliBarDrawer] && chip(c.Key("bili-drawer-toggle"), onOff(bp.drawerOpen, "收起栏", "展开栏"), bp.drawerOpen).Label("切换侧栏").Clicked() {
				bp.drawerOpen = !bp.drawerOpen
			}
		})
	})
}

// The items of the B 站 player's bar that give way when it is too narrow for
// all of them, as hgBarItem: in this order, the first kept longest. Play, the
// time, the volume, 网页全屏 and 全屏 always show.
const (
	biliBarDrawer = iota // the comments and the parts beside, or over, the video
	biliBarNav           // 上一集 and 下一集
	biliBarDanmaku
	biliBarQuality
	biliBarSpeed
	biliBarSubtitle
	biliBarDanmakuSet
	biliBarClear
)

// biliBarBase is what the bar always shows, the time as long as an hour's
// (measured 2026-11-29): padding, play, time, volume, the two fills, gaps, the
// least room between.
const biliBarBase = 20 + 32 + 110 + 33 + 32 + 32 + 5*4 + 8

func (a *app) biliProgress(c *ui.Context, bp *biliPlayer, at, dur time.Duration) {
	bar := ui.Box(c.Key("bili-progress")).Height(18).Margin(0, 12).Cursor(ui.CursorPointer).Label("进度")
	w := bar.Bounds().W
	frac := func(x float32) float32 {
		if w <= 0 {
			return 0
		}
		return max(0, min(1, x/w))
	}
	bar.HandleInput(func(ev ui.InputEvent) bool {
		switch {
		case ev.Kind == ui.InputPointerDown && ev.Button == 0 && dur > 0 && bp.pl.vp != nil:
			bp.dragging, bp.dragAt = true, frac(ev.X)
			return true
		case ev.Kind == ui.InputPointerMove && bp.dragging:
			bp.dragAt = frac(ev.X)
			return true
		case ev.Kind == ui.InputPointerUp && bp.dragging:
			bp.dragging = false
			if !ev.Canceled {
				a.biliSeek(bp, time.Duration(float64(dur)*float64(frac(ev.X))))
			}
			return true
		}
		return false
	})

	f := float32(0)
	if dur > 0 {
		f = min(1, float32(at)/float32(dur))
	}
	if bp.dragging {
		f = bp.dragAt
	}
	px, _, over := bar.PointerPosition()
	hot := over || bp.dragging
	pointer := frac(px)
	if bp.dragging {
		pointer = bp.dragAt
	}
	bar.Draw(func(p *ui.Painter, r ui.Rect) {
		f := f
		if bp.pl.vp != nil && !bp.dragging && dur > 0 {
			f = min(1, float32(bp.at())/float32(dur))
			if !bp.paused {
				p.AnimationFrameRate(progressFPS)
			}
		}
		h := float32(3)
		if hot {
			h = 5
		}
		y := r.Y + r.H/2 - h/2
		p.Fill(ui.Rect{X: r.X - 1, Y: y - 1, W: r.W + 2, H: h + 2}, ui.RGBA(0, 0, 0, 0.25), h/2+1)
		p.Fill(ui.Rect{X: r.X, Y: y, W: r.W, H: h}, ui.RGBA(255, 255, 255, 0.3), h/2)
		if hot && !bp.dragging && pointer > f {
			p.Fill(ui.Rect{X: r.X, Y: y, W: r.W * pointer, H: h}, ui.RGBA(255, 255, 255, 0.5), h/2)
		}
		p.Fill(ui.Rect{X: r.X, Y: y, W: r.W * f, H: h}, pal.accent, h/2)
		if dur > 0 && len(bp.chapters) > 0 {
			for _, ch := range bp.chapters {
				if ch.From <= 0 || ch.From >= dur {
					continue
				}
				cf := float32(ch.From) / float32(dur)
				p.Fill(ui.Rect{X: r.X + r.W*cf - 1, Y: y - 1, W: 2, H: h + 2}, ui.RGBA(255, 255, 255, 0.85), 1)
			}
		}
		if hot {
			const k = 13
			p.Fill(ui.Rect{X: r.X + r.W*f - k/2, Y: y + h/2 - k/2, W: k, H: k}, white, k/2)
		}
	})
	if hot && dur > 0 && w > 0 {
		bar.Children(func() {
			hoverAt := time.Duration(float64(dur) * float64(pointer))
			tipText := biliClock(hoverAt)
			tipW := float32(60)
			if ch, ok := bili.ActiveChapter(bp.chapters, hoverAt); ok && ch.Title != "" {
				tipText = tipText + " · " + ch.Title
				tipW = min(max(120, float32(len([]rune(tipText))*10+24)), min(280, w))
			}
			x := max(0, min(w-tipW, w*pointer-tipW/2))
			ui.Box(c.Key("bili-tip")).Absolute().Bottom(20).Left(x).Width(tipW).Height(24).PaddingX(8).Radius(6).Center().
				Background(ui.RGBA(0, 0, 0, 0.78)).PassThrough().Children(func() {
				ui.Text(c, tipText).FontSize(11.5).FontWeight(600).TextColor(white).SingleLine()
			})
		})
	}
}

func (a *app) biliQualityMenu(c *ui.Context, bp *biliPlayer) {
	label := bp.pb.QualityLabel
	if label == "" {
		label = "720P"
	}
	btn := chip(c.Key("bili-quality"), label, bp.pb.Quality > 0)
	btn.Label("清晰度：" + label)
	if btn.Clicked() {
		bp.qualityOpen = !bp.qualityOpen
		if bp.qualityOpen {
			bp.speedOpen, bp.volumeOpen, bp.dmSettingsOpen, bp.subtitleOpen, bp.coinOpen = false, false, false, false, false
		}
	}
	opts := bp.pb.AcceptQualities
	if len(opts) == 0 {
		opts = []bili.QualityOption{{QN: 64, Label: "高清 720P"}, {QN: 16, Label: "流畅 360P"}}
	}
	barMenu(c, "bili-quality-menu", btn, &bp.qualityOpen, 154, func() {
		for _, opt := range opts {
			disp := opt.Label
			if opt.NeedVIP && !strings.Contains(disp, "大会员") {
				disp += " · 大会员"
			} else if opt.NeedLogin && !strings.Contains(disp, "登录") {
				disp += " · 登录"
			}
			if choice(c, disp, opt.QN == bp.pb.Quality).Clicked() {
				bp.qualityOpen = false
				if opt.NeedLogin && (a.bili == nil || !a.bili.signedIn) {
					a.toast = "扫码登录后解锁 1080P 高清画质"
					a.biliOpenLogin()
					continue
				}
				if opt.NeedVIP && (a.bili == nil || !a.bili.account.IsVIP()) {
					a.toast = "该清晰度需 B 站大会员账号"
					continue
				}
				a.biliSetQuality(opt.QN, opt.Label)
			}
		}
	})
}

func (a *app) biliSpeedMenu(c *ui.Context, bp *biliPlayer) {
	label := "倍速"
	if a.speed != 0 && a.speed != 1 {
		label = strconv.FormatFloat(a.speed, 'f', -1, 64) + "x"
	}
	btn := chip(c.Key("bili-speed"), label, a.speed != 0 && a.speed != 1)
	btn.Label("倍速：" + label)
	if btn.Clicked() {
		bp.speedOpen = !bp.speedOpen
		if bp.speedOpen {
			bp.qualityOpen, bp.volumeOpen, bp.dmSettingsOpen, bp.subtitleOpen, bp.coinOpen = false, false, false, false, false
		}
	}
	barMenu(c, "bili-speed-menu", btn, &bp.speedOpen, 84, func() {
		for _, sp := range speeds {
			name := strconv.FormatFloat(sp, 'f', -1, 64) + "x"
			if choice(c, name, sp == a.speed || a.speed == 0 && sp == 1).Clicked() {
				bp.speedOpen = false
				a.setSpeed(sp)
			}
		}
	})
}

func (a *app) biliVolumeButton(c *ui.Context, bp *biliPlayer) {
	icon := iconVolume
	if a.muted || a.volume == 0 {
		icon = iconMuted
	}
	btn := iconButton(c.Key("bili-volume"), icon, 17, white, "音量")
	if btn.Clicked() {
		bp.volumeOpen = !bp.volumeOpen
		if bp.volumeOpen {
			bp.qualityOpen, bp.speedOpen, bp.dmSettingsOpen, bp.subtitleOpen, bp.coinOpen = false, false, false, false, false
		}
	}
	barMenu(c, "bili-volume-menu", btn, &bp.volumeOpen, 48, func() {
		ui.Text(c, fmt.Sprint(int(math.Round(a.loudness()*100)))).FontSize(12).TextColor(vid.text).AlignSelf(ui.Center).Margin(4, 0)
		const knob, track = 14, 4
		v := a.volume
		if a.muted {
			v = 0
		}
		sl := ui.SliderBase(c.Key("bili-volume-slider"), &v, 0, 1).Vertical().Size(knob+12, 110).PaddingY(knob / 2).Step(0.01).
			AlignSelf(ui.Center).FocusRing(false).Label("音量大小")
		if sl.Changed() {
			a.setVolume(v, false)
		}
		sl.Draw(func(p *ui.Painter, r ui.Rect) {
			top, foot := r.Y+knob/2, r.Y+r.H-knob/2
			x := r.X + (r.W-track)/2
			y := foot - (foot-top)*float32(v)
			p.Fill(ui.Rect{X: x, Y: top - track/2, W: track, H: foot - top + track}, ui.RGBA(255, 255, 255, 0.2), track/2)
			p.Fill(ui.Rect{X: x, Y: y, W: track, H: foot - y + track/2}, pal.accent, track/2)
			p.Fill(ui.Rect{X: r.X + (r.W-knob)/2, Y: y - knob/2, W: knob, H: knob}, white, knob/2)
		})
		m := iconButton(c.Key("bili-mute"), onOff(a.muted, iconMuted, iconVolume), 15, vid.text, onOff(a.muted, "取消静音", "静音")).AlignSelf(ui.Center)
		if m.Clicked() {
			if a.volume == 0 {
				a.volume = 0.5
			}
			a.setVolume(a.volume, !a.muted)
		}
	})
}

// --- Classic bilibili.com Right Sidebar (UP/Bangumi Card + 选集/评论/相关推荐/弹幕) ---

func (a *app) biliDrawer(c *ui.Context, b *biliApp, bp *biliPlayer, sideW float32) {
	bp.drawerW = sideW
	// One panel: who made it, the bullet comments, then the episodes, comments
	// and related videos, apart by hairlines.
	ui.Column(c.Key("bili-drawer")).Width(sideW).MinHeight(0).Radius(12).Clip().
		Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
		ui.Row(c.Key("bili-drawer-head")).Padding(12, 12, 12, 16).Gap(10).AlignItems(ui.Center).Children(func() {
			if bp.pgc != nil {
				if bp.pgc.Cover != "" {
					ui.Box(c).Size(44, 58).Radius(6).Clip().Background(pal.well).Children(func() {
						if bmp := b.img.getSized(bili.ResizeImageURL(bp.pgc.Cover, 160, 220), thumbEdge); bmp != nil {
							ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
						}
					})
				}
				ui.Column(c).Gap(3).Grow(1).Shrink(1).MinWidth(0).Children(func() {
					ui.Text(c, biliFirstNonEmpty(bp.pgc.Title, bp.video.Title)).FontSize(14).FontWeight(700).TextColor(pal.strong).SingleLine()
					meta := biliFirstNonEmpty(bp.pgc.IndexShow, bp.pgc.Areas)
					if bp.pgc.Score != "" {
						meta = fmt.Sprintf("★ %s · %s", bp.pgc.Score, meta)
					}
					if meta != "" {
						ui.Text(c, meta).FontSize(12).TextColor(pal.muted).SingleLine()
					}
				})
				if iconButton(c.Key("bili-drawer-close"), iconClose, 14, pal.muted, "收起侧栏").Clicked() {
					bp.drawerOpen = false
				}
			} else {
				upBtn := ui.ButtonBase(c.Key("bili-open-up-space")).Row().Grow(1).Shrink(1).MinWidth(0).Gap(10).
					AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label(biliFirstNonEmpty(bp.video.Owner.Name, "UP主"))
				upBtn.Children(func() {
					a.biliAvatar(c, b, bp.video.Owner.Avatar, bp.video.Owner.Name, 34)
					ui.Column(c).Gap(2).Shrink(1).MinWidth(0).Children(func() {
						ui.Text(c, biliFirstNonEmpty(bp.video.Owner.Name, "UP主")).FontSize(14).FontWeight(600).
							TextColor(onOff(upBtn.Hovered(), pal.accent, pal.strong)).SingleLine()
						if bp.ownerFans > 0 {
							ui.Text(c, "粉丝 "+biliCount(bp.ownerFans)).FontSize(12).TextColor(pal.muted).SingleLine()
						}
					})
				})
				if upBtn.Clicked() && bp.video.Owner.MID > 0 {
					a.biliOpenSpace(bp.video.Owner.MID, bp.video.Owner.Name, bp.video.Owner.Avatar)
				}
				a.biliFollowButton(c, bp)
				if iconButton(c.Key("bili-drawer-close"), iconClose, 14, pal.muted, "收起侧栏").Clicked() {
					bp.drawerOpen = false
				}
			}
		})

		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
		ui.Column(c.Key("bili-drawer-main")).Grow(1).MinHeight(0).Children(func() {
			type tabSpec struct {
				idx   int
				key   string
				label string
			}
			var tabs []tabSpec
			if bp.hasCollection() {
				partsLbl := "选集"
				if bp.pgc != nil && len(bp.pgc.Episodes) > 0 {
					partsLbl = fmt.Sprintf("选集 %d", len(bp.pgc.Episodes))
				} else if len(bp.detail.Pages) > 1 {
					partsLbl = fmt.Sprintf("选集 %d", len(bp.detail.Pages))
				}
				tabs = append(tabs, tabSpec{idx: biliDrawerTabParts, key: "parts", label: partsLbl})
			} else if bp.drawerTab == biliDrawerTabParts {
				bp.drawerTab = biliDrawerTabComments
			}
			cmLabel := "评论"
			if bp.comments != nil && bp.comments.total > 0 {
				cmLabel = "评论 " + biliCount(bp.comments.total)
			}
			tabs = append(tabs, tabSpec{idx: biliDrawerTabComments, key: "comments", label: cmLabel})
			if bp.pgc == nil || strings.HasPrefix(bp.video.BVID, "BV") {
				tabs = append(tabs, tabSpec{idx: biliDrawerTabRelated, key: "related", label: "相关推荐"})
			} else if bp.drawerTab == biliDrawerTabRelated {
				bp.drawerTab = biliDrawerTabParts
			}
			tabs = append(tabs, tabSpec{idx: biliDrawerTabDanmaku, key: "danmaku", label: "弹幕"})

			ui.Row(c.Key("bili-drawer-tabs")).Height(42).PaddingX(14).Gap(18).AlignItems(ui.Center).Children(func() {
				for _, tb := range tabs {
					on := bp.drawerTab == tb.idx
					if a.biliUnderlineTab(c, "bili-dtab:"+tb.key, tb.label, on) {
						bp.drawerTab = tb.idx
						switch tb.idx {
						case biliDrawerTabComments:
							if bp.comments != nil && !bp.comments.loaded && !bp.comments.loading {
								a.biliLoadComments(bp.comments, false)
							}
						case biliDrawerTabRelated:
							if !bp.relatedLoaded && !bp.relatedLoading {
								a.biliLoadRelated(bp)
							}
						case biliDrawerTabDanmaku:
							if !bp.dmLoaded && !bp.dmLoading {
								a.biliLoadDanmaku(bp, bp.currentCID(), bp.duration())
							}
						}
					}
				}
			})
			ui.Box(c).FillWidth().Height(1).Background(pal.hairline)

			switch bp.drawerTab {
			case biliDrawerTabParts:
				a.biliPartsDrawerBody(c, b, bp)
			case biliDrawerTabRelated:
				a.biliRelatedDrawerBody(c, b, bp)
			case biliDrawerTabDanmaku:
				a.biliDanmakuDrawerBody(c, bp)
			default:
				a.biliCommentsDrawerBody(c, b, bp)
			}
		})
	})
}

// biliEpisodeRow is one row of 选集, read as 相关推荐's are: the cover with
// its length on it where the episode has one, else the length under the
// title; the one playing tinted, its title in the accent.
func (a *app) biliEpisodeRow(c *ui.Context, b *biliApp, bp *biliPlayer, key, title, cover string, dur time.Duration, active bool) bool {
	return a.biliSideRow(c, b, bp, key, title, cover, dur, active, func() {
		switch {
		case active:
			ui.Text(c, "正在播放").FontSize(12).TextColor(pal.accent).SingleLine()
		case cover == "" && dur > 0:
			ui.Text(c, biliClock(dur)).FontSize(12).TextColor(pal.faint).SingleLine()
		}
	}) && !active
}

// biliSideRow is a video in the side panel, 选集's or 相关推荐's (sideRow).
func (a *app) biliSideRow(c *ui.Context, b *biliApp, bp *biliPlayer, key, title, cover string, dur time.Duration, active bool, sub func()) bool {
	var bmp *ui.Bitmap
	if cover != "" && b != nil && b.img != nil {
		bmp = b.img.getSized(bili.ResizeImageURL(cover, 384, 216), thumbEdge)
	}
	length := ""
	if dur > 0 {
		length = biliClock(dur)
	}
	return sideRow(c, key, title, cover != "", bmp, length, bp.drawerW, active, sub).Clicked()
}

func (a *app) biliPartsDrawerBody(c *ui.Context, b *biliApp, bp *biliPlayer) {
	if bp.pgc != nil && len(bp.pgc.Episodes) > 0 {
		eps := bp.pgc.Episodes
		if !bp.epGridInit {
			bp.epGridMode = len(eps) > 12
			bp.epGridInit = true
		}
		ui.Row(c.Key("bili-pgc-parts-head")).Padding(10, 14, 6, 14).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, fmt.Sprintf("正片选集（%d/%d）", bp.pgcEpIdx+1, len(eps))).FontSize(12).FontWeight(600).TextColor(pal.faint).Grow(1)
			if bp.pgcEpIdx > 0 {
				loc := ui.ButtonBase(c.Key("bili-pgc-locate")).Height(22).PaddingX(7).Radius(5).Center().FocusRing(false).Label("定位当前集")
				loc.Background(onOff(loc.Hovered(), pal.pillHoverBg, pal.pillBg)).Children(func() {
					ui.Text(c, "定位").FontSize(11).TextColor(pal.muted).SingleLine()
				})
				if loc.Clicked() {
					row := bp.pgcEpIdx
					if bp.epGridMode {
						row = bp.pgcEpIdx / 5
					}
					bp.partsList.ScrollTo(row, ui.Center)
				}
			}
			// Classic bilibili.com Grid / List switcher
			modeBtn := ui.ButtonBase(c.Key("bili-pgc-mode")).Height(22).PaddingX(8).Radius(5).Center().FocusRing(false).Label("切换视图")
			modeBtn.Background(onOff(modeBtn.Hovered(), pal.pillHoverBg, pal.pillBg)).Children(func() {
				ui.Text(c, onOff(bp.epGridMode, "列表", "网格")).FontSize(11).FontWeight(500).TextColor(pal.muted).SingleLine()
			})
			if modeBtn.Clicked() {
				bp.epGridMode = !bp.epGridMode
				bp.partsList = ui.ListState{}
			}
		})

		if bp.epGridMode {
			const cols = 5
			nRows := (len(eps) + cols - 1) / cols
			bp.partsList.KeepOffset = true
			bp.partsList.Key = func(row int) any { return row }
			ui.List(c.Key(fmt.Sprintf("bili-pgc-ep-grid:%d", bp.pgc.SeasonID)), &bp.partsList, nRows, func(row int) {
				start := row * cols
				ui.Row(c).Padding(4, 14).Gap(8).AlignItems(ui.Center).Children(func() {
					for j := range cols {
						idx := start + j
						if idx >= len(eps) {
							ui.Box(c).Grow(1).Basis(0).MinWidth(0)
							continue
						}
						ep := eps[idx]
						active := idx == bp.pgcEpIdx
						shortNum := strings.TrimSpace(ep.Title)
						if shortNum == "" {
							shortNum = fmt.Sprint(idx + 1)
						}
						cell := ui.ButtonBase(c.Key(fmt.Sprintf("bpgcg:%d:%d", idx, ep.EPID))).Height(42).Radius(6).Clip().
							Grow(1).Basis(0).MinWidth(0).Center().FocusRing(false).Label(pgcEpisodeLabel(ep))
						switch {
						case active:
							cell.Background(pal.accent)
						case cell.Hovered():
							cell.Background(pal.pillHoverBg).Border(1, pal.accent.Alpha(0.45))
						default:
							cell.Background(pal.pillBg).Border(1, pal.cardBorder)
						}
						cell.Children(func() {
							num := ui.Text(c, shortNum).FontSize(12).FontWeight(onOff(active, 700, 500)).
								TextColor(onOff(active, white, pal.text)).SingleLine()
							if ep.Badge != "" {
								num.Padding(6, 0, 0, 0)
							}
							if ep.Badge != "" {
								ui.Box(c).Absolute().Top(0).Right(0).Padding(1, 3).Radius(0, 6, 0, 4).
									Background(onOff(active, ui.RGBA(0, 0, 0, 0.28), pal.accent)).Children(func() {
									ui.Text(c, ep.Badge).FontSize(8).FontWeight(700).TextColor(white).SingleLine()
								})
							}
						})
						if cell.Clicked() && !active {
							a.biliPlayPGCEpisode(idx)
						}
					}
				})
			}).Grow(1).Padding(2, 0, 12, 0)
			return
		}

		bp.partsList.KeepOffset = true
		bp.partsList.Key = func(row int) any { return eps[row].EPID }
		ui.List(c.Key(fmt.Sprintf("bili-pgc-ep-list:%d", bp.pgc.SeasonID)), &bp.partsList, len(eps), func(row int) {
			ep := eps[row]
			active := row == bp.pgcEpIdx
			title := pgcEpisodeLabel(ep)
			if ep.Badge != "" {
				title = ep.Badge + " · " + title
			}
			if a.biliEpisodeRow(c, b, bp, fmt.Sprintf("bpgcep:%d:%d", row, ep.EPID), title, ep.Cover, ep.Duration, active) {
				a.biliPlayPGCEpisode(row)
			}
		}).Grow(1).Padding(2, 8, 12, 8)
		return
	}

	// Build unified virtualized rows for multi-P pages and/or UGC season episodes.
	type partRow struct {
		isHeader bool
		header   string
		pageIdx  int
		seasonEp *bili.SeasonEpisode
	}
	var rows []partRow
	if len(bp.detail.Pages) > 1 {
		rows = append(rows, partRow{isHeader: true, header: fmt.Sprintf("视频选集（%d/%d）", bp.partIdx+1, len(bp.detail.Pages))})
		for i := range bp.detail.Pages {
			rows = append(rows, partRow{pageIdx: i})
		}
	}
	if sn := bp.detail.Season; sn != nil && len(sn.Episodes) > 1 {
		rows = append(rows, partRow{isHeader: true, header: "合集 · " + biliFirstNonEmpty(sn.Title, "视频合集")})
		for i := range sn.Episodes {
			ep := sn.Episodes[i]
			rows = append(rows, partRow{pageIdx: -1, seasonEp: &ep})
		}
	}
	if len(rows) == 0 {
		return
	}
	bp.partsList.KeepOffset = true
	bp.partsList.Key = func(row int) any {
		r := rows[row]
		if r.isHeader {
			return "hdr:" + r.header
		}
		if r.seasonEp != nil {
			return "sn:" + r.seasonEp.BVID
		}
		return fmt.Sprintf("pg:%d", bp.detail.Pages[r.pageIdx].CID)
	}
	ui.List(c.Key("bili-parts-list:"+bp.video.BVID), &bp.partsList, len(rows), func(row int) {
		r := rows[row]
		if r.isHeader {
			ui.Box(c).Padding(8, 12, 4, 12).Children(func() {
				ui.Text(c, r.header).FontSize(12).FontWeight(600).TextColor(pal.faint).SingleLine()
			})
			return
		}
		if r.seasonEp != nil {
			ep := *r.seasonEp
			active := ep.BVID == bp.video.BVID
			if a.biliEpisodeRow(c, b, bp, fmt.Sprintf("bseason:%d:%s", row, ep.BVID), biliFirstNonEmpty(ep.Title, ep.BVID), ep.Cover, ep.Duration, active) {
				a.biliOpenVideo(bili.Video{
					AID:      ep.AID,
					BVID:     ep.BVID,
					CID:      ep.CID,
					Title:    ep.Title,
					Cover:    ep.Cover,
					Duration: ep.Duration,
					Owner:    bp.video.Owner,
				})
			}
			return
		}
		pg := bp.detail.Pages[r.pageIdx]
		active := r.pageIdx == bp.partIdx
		title := fmt.Sprintf("P%d  %s", pg.Index, biliFirstNonEmpty(pg.Part, fmt.Sprintf("第%d部分", pg.Index)))
		if a.biliEpisodeRow(c, b, bp, fmt.Sprintf("bpart:%d:%d", r.pageIdx, pg.CID), title, "", pg.Duration, active) {
			a.biliPlayPart(r.pageIdx)
		}
	}).Grow(1).Padding(4, 8, 12, 8)
}

func (a *app) biliCommentsDrawerBody(c *ui.Context, b *biliApp, bp *biliPlayer) {
	f := bp.comments
	if f == nil {
		return
	}
	// Hot / Latest: two quiet words heading the list.
	ui.Row(c.Key("bili-cm-sort")).Height(36).PaddingX(16).Gap(14).AlignItems(ui.Center).Children(func() {
		for _, s := range []struct {
			mode       int
			key, label string
		}{{3, "bcm-hot", "最热"}, {2, "bcm-new", "最新"}} {
			on := f.sortMode == s.mode
			btn := ui.ButtonBase(c.Key(s.key)).Height(28).Center().FocusRing(false).Label(s.label)
			tc := pal.faint
			if on {
				tc = pal.strong
			} else if btn.Hovered() {
				tc = pal.text
			}
			btn.Children(func() {
				ui.Text(c, s.label).FontSize(13.5).FontWeight(onOff(on, 600, 500)).TextColor(tc).SingleLine()
			})
			if btn.Clicked() && !on {
				f.sortMode = s.mode
				a.biliLoadComments(f, true)
			}
		}
	})

	// Comment / Reply composer, kept at the panel's foot under the list.
	composer := func() {
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
		ui.Column(c.Key("bili-cm-composer")).Padding(10, 14, 12, 14).Gap(5).Children(func() {
			if bp.cmReplyRoot > 0 {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "回复 @"+biliFirstNonEmpty(bp.cmReplyToName, "用户")).FontSize(11).FontWeight(600).TextColor(pal.accent).SingleLine().Grow(1)
					if iconButton(c.Key("bili-cm-reply-cancel"), iconClose, 11, pal.muted, "取消回复").Clicked() {
						bp.cmReplyRoot = 0
						bp.cmReplyParent = 0
						bp.cmReplyToName = ""
					}
				})
			}
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				ph := "发一条友善的评论…"
				if bp.cmReplyRoot > 0 {
					ph = "写下回复内容…"
				}
				in := ui.TextInput(c.Key("bili-cm-input"), &bp.cmDraft).Bind(&bp.cmInputBox).Grow(1).Height(36).
					Placeholder(ph).FontSize(13.5).Label("评论输入框")
				if bp.cmWantFocus {
					in.Focus()
					bp.cmWantFocus = false
				}
				if in.Submitted() {
					a.biliPostComment(bp)
				}
				if ui.Button(c.Key("bili-cm-send"), onOff(bp.cmSending, "…", "发布")).Disabled(bp.cmSending || strings.TrimSpace(bp.cmDraft) == "").Clicked() {
					a.biliPostComment(bp)
				}
			})
		})
	}

	if f.err != "" && len(f.items) == 0 {
		ui.Column(c.Key("bili-cm-err")).Grow(1).Padding(12, 14).Children(func() {
			a.biliErrorBanner(c, "comments", f.err, func() {
				a.biliLoadComments(f, true)
			})
		})
		composer()
		return
	}

	nItems := len(f.items)
	totalRows := nItems + 1
	f.list.KeepOffset = true
	f.list.Key = func(row int) any {
		if row == nItems {
			return "bcm-foot"
		}
		return f.items[row].RPID
	}

	ui.List(c.Key(fmt.Sprintf("bili-cm-list:%d:%d", f.aid, f.sortMode)), &f.list, totalRows, func(row int) {
		if row >= nItems-2 && f.hasMore && !f.loading && f.err == "" {
			a.biliLoadComments(f, false)
		}
		if row == nItems {
			ui.Column(c.Key("bcm-foot")).Padding(12, 14, 20, 14).AlignItems(ui.Center).Gap(6).Children(func() {
				switch {
				case f.loading:
					ui.Text(c, "正在加载评论…").FontSize(12).TextColor(pal.faint)
				case f.err != "":
					a.biliErrorBanner(c, "comments-more", f.err, func() { a.biliLoadComments(f, false) })
				case f.guestLimited && !b.signedIn:
					ui.Text(c, "当前为游客模式，仅展示部分热门评论").FontSize(11.5).TextColor(pal.faint).TextAlign(ui.Center)
					if ui.Button(c.Key("bili-cm-login"), "扫码登录解锁全部评论").Clicked() {
						a.biliOpenLogin()
					}
				case f.loaded && nItems == 0:
					ui.Text(c, "暂无评论").FontSize(12).TextColor(pal.faint)
				case f.loaded && !f.hasMore:
					ui.Text(c, "没有更多评论了").FontSize(11.5).TextColor(pal.faint)
				}
			})
			return
		}
		a.biliCommentItem(c, b, bp, f, f.items[row])
	}).Grow(1)
	composer()
}

func (a *app) biliDanmakuDrawerBody(c *ui.Context, bp *biliPlayer) {
	at := bp.currentPos()
	if len(bp.danmaku) == 0 {
		ui.Column(c.Key("bili-dm-empty")).Grow(1).Center().Padding(20).Children(func() {
			msg := "本视频暂无弹幕"
			if bp.dmLoading {
				msg = "正在加载分段弹幕…"
			}
			ui.Text(c, msg).FontSize(12.5).TextColor(pal.faint)
		})
		return
	}

	nItems := len(bp.danmaku)
	bp.dmList.KeepOffset = true
	bp.dmList.Key = func(row int) any {
		d := bp.danmaku[row]
		if d.ID > 0 {
			return d.ID
		}
		return fmt.Sprintf("%d:%d", row, d.At.Milliseconds())
	}
	ui.List(c.Key("bili-dm-list"), &bp.dmList, nItems, func(row int) {
		d := bp.danmaku[row]
		near := at > 0 && d.At >= at-2*time.Second && d.At <= at+3*time.Second
		itemBtn := ui.ButtonBase(c.Key(fmt.Sprintf("bdm:%d", row))).Row().Padding(6, 12).Gap(10).
			AlignItems(ui.Start).FocusRing(false).Label(fmt.Sprintf("%s %s", biliClock(d.At), d.Text))
		switch {
		case itemBtn.Hovered():
			itemBtn.Background(pal.hover)
		case near:
			itemBtn.Background(pal.accent.Alpha(0.08))
		}
		itemBtn.Children(func() {
			ui.Text(c, biliClock(d.At)).FontSize(11).FontWeight(500).
				TextColor(onOff(near, pal.accent, pal.faint)).Width(42).SingleLine()
			ui.Text(c, d.Text).FontSize(12).TextColor(onOff(near, pal.strong, pal.text)).
				MaxLines(2).Grow(1).Shrink(1).MinWidth(0)
		})
		if itemBtn.Clicked() {
			a.biliSeek(bp, d.At)
		}
	}).Grow(1).Padding(4, 8, 8, 8)
}

func (a *app) biliRelatedDrawerBody(c *ui.Context, b *biliApp, bp *biliPlayer) {
	if len(bp.related) == 0 {
		ui.Column(c.Key("bili-rel-empty")).Grow(1).Center().Padding(20).Children(func() {
			msg := "暂无相关推荐"
			if bp.relatedLoading {
				msg = "正在加载相关推荐…"
			}
			ui.Text(c, msg).FontSize(12.5).TextColor(pal.faint)
		})
		return
	}
	bp.relatedList.KeepOffset = true
	bp.relatedList.Key = func(row int) any { return bp.related[row].BVID }
	ui.List(c.Key("bili-rel-list"), &bp.relatedList, len(bp.related), func(row int) {
		v := bp.related[row]
		if a.biliSideRow(c, b, bp, "brel:"+v.BVID, v.Title, v.Cover, v.Duration, false, func() {
			ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
				biliUPBadge(c)
				ui.Text(c, v.Owner.Name).FontSize(12).TextColor(pal.faint).SingleLine().Shrink(1).MinWidth(0)
			})
			ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, iconPlay).Size(10, 10).TextColor(pal.faint)
					ui.Text(c, biliCount(v.Stat.View)).FontSize(12).TextColor(pal.faint).SingleLine()
				})
				if v.Stat.Danmaku > 0 {
					ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
						ui.Text(c, "弹").FontSize(10.5).FontWeight(600).TextColor(pal.faint).SingleLine()
						ui.Text(c, biliCount(v.Stat.Danmaku)).FontSize(12).TextColor(pal.faint).SingleLine()
					})
				}
			})
		}) {
			a.biliOpenVideo(v)
		}
	}).Grow(1).Padding(4, 8, 12, 8)
}
