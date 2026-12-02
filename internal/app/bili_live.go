package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/bili"
	"douyin/internal/dy"
	"douyin/internal/media"
)

const biliLiveMaxMessages = 300

type biliLiveList struct {
	items   []bili.LiveRoom
	seen    map[int64]bool
	page    int
	hasMore bool
	loaded  bool
	loading bool
	err     string
	gen     int
	list    ui.ListState
}

func newBiliLiveList() *biliLiveList {
	return &biliLiveList{seen: map[int64]bool{}, page: 1, hasMore: true}
}

func (l *biliLiveList) reset() {
	l.gen++
	l.items = nil
	l.seen = map[int64]bool{}
	l.page = 1
	l.hasMore = true
	l.loaded = false
	l.loading = false
	l.err = ""
	l.list = ui.ListState{}
}

func (l *biliLiveList) appendUnique(items []bili.LiveRoom) {
	if l.seen == nil {
		l.seen = map[int64]bool{}
	}
	for _, r := range items {
		if r.RoomID > 0 {
			if l.seen[r.RoomID] {
				continue
			}
			l.seen[r.RoomID] = true
		}
		l.items = append(l.items, r)
	}
}

type biliLiveMsg struct {
	seq      int64
	kind     bili.LiveEventKind
	user     string
	text     string
	giftName string
	giftNum  int
	price    float64
	at       time.Duration // elapsed time since room opened for on-screen danmaku
}

type biliLivePlayer struct {
	room    bili.LiveRoom
	pb      bili.LivePlayback
	wantQN  int
	pl      players
	loading bool
	cancel  context.CancelFunc
	loadGen int
	errMsg  string
	paused  bool

	hud            hgStageHUD
	qualityOpen    bool
	volumeOpen     bool
	dmSettingsOpen bool
	drawerOpen     bool
	drawerInit     bool

	following  bool
	followBusy bool

	// Real-time WebSocket danmaku & live chat
	startedAt   time.Time
	wsStop      func()
	wsGen       int
	wsOnline    bool
	msgSeq      int64
	messages    []biliLiveMsg
	screenDMs   []bili.Danmaku // live bullets fed to GPU danmakuLayer
	dm          dmField
	chatList    ui.ListState
	chatDraft   string
	chatBox     ui.Handle
	chatSending bool
}

func (lp *biliLivePlayer) releaseStream() {
	if lp == nil {
		return
	}
	if lp.cancel != nil {
		lp.cancel()
		lp.cancel = nil
	}
	lp.loading = false
	lp.loadGen++
	lp.pl.close()
	lp.pl = players{}
}

func (lp *biliLivePlayer) closeAll() {
	if lp == nil {
		return
	}
	lp.releaseStream()
	lp.wsGen++
	if lp.wsStop != nil {
		lp.wsStop()
		lp.wsStop = nil
	}
	lp.wsOnline = false
}

func (lp *biliLivePlayer) applyVolume(gain float64, muted bool) {
	if lp == nil {
		return
	}
	if lp.pl.live != nil {
		lp.pl.live.SetMuted(muted)
		lp.pl.live.SetLoudnessNorm(loudnessNormNow.Load())
		lp.pl.live.SetVolume(gain)
	}
	if cp, ok := lp.pl.vp.(hgClockPlayer); ok {
		cp.SetMuted(muted)
		cp.SetVolume(gain)
	}
}

func (a *app) biliLivePlaying() bool {
	if a.mode != modeBili || a.bili == nil {
		return false
	}
	top := a.bili.top()
	return top != nil && top.kind == biliPageLive
}

func (a *app) biliStopLive() {
	if a.bili != nil && a.bili.live != nil {
		a.bili.live.closeAll()
		a.bili.live = nil
	}
	a.mainVideo.hide()
	a.mainVideo.player = nil
	if a.theater || a.fullScreen() {
		a.setFullScreen(false)
	}
}

func (a *app) biliLoadLiveLobby(reset bool) {
	b := a.bili
	if b == nil || b.svc == nil {
		return
	}
	if b.liveLobby == nil {
		b.liveLobby = newBiliLiveList()
	}
	l := b.liveLobby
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
		items, hasMore, err := svc.LiveRecommend(ctx, reqPage)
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

// biliOpenLive enters a Bilibili live room, resolves its HLS-TS stream, and
// connects the real-time WebSocket danmaku feed.
func (a *app) biliOpenLive(room bili.LiveRoom) {
	if room.RoomID <= 0 {
		return
	}
	b := a.ensureBili()
	a.biliStopPlayer()
	a.biliStopLive()

	lp := &biliLivePlayer{
		room:      room,
		startedAt: time.Now(),
	}
	p := &biliPage{
		kind:  biliPageLive,
		title: biliFirstNonEmpty(room.Title, fmt.Sprintf("直播间 %d", room.RoomID)),
		live:  room,
	}
	if top := b.top(); top != nil && top.kind == biliPageLive {
		b.stack[len(b.stack)-1] = p
	} else {
		b.stack = append(b.stack, p)
	}
	b.live = lp

	a.biliLoadLiveInfo(lp, p)
	a.biliLoadLiveStream(lp)
	a.biliConnectLiveWS(lp)
}

func (a *app) biliLoadLiveInfo(lp *biliLivePlayer, p *biliPage) {
	b := a.bili
	if b == nil || b.svc == nil || lp == nil {
		return
	}
	roomID, svc := lp.room.RoomID, b.svc
	signedIn := b.signedIn
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		info, err := svc.LiveRoomInfo(ctx, roomID)
		var (
			following bool
			prof      bili.SpaceProfile
			hasProf   bool
		)
		uid := lp.room.UID
		if err == nil && info.UID > 0 {
			uid = info.UID
		}
		if uid > 0 && lp.room.UName == "" {
			if sp, perr := svc.SpaceProfile(ctx, uid); perr == nil && sp.Name != "" {
				prof = sp
				hasProf = true
			}
		}
		if signedIn && uid > 0 {
			following, _ = svc.AuthorRelation(ctx, uid)
		}
		cancel()
		a.post(func() {
			if a.bili != b || b.live != lp {
				return
			}
			if err == nil {
				if info.Title != "" {
					lp.room.Title = info.Title
					if p != nil {
						p.title = info.Title
					}
				}
				if info.UID > 0 {
					lp.room.UID = info.UID
				}
				if info.Cover != "" {
					lp.room.Cover = info.Cover
				}
				if info.AreaName != "" {
					lp.room.AreaName = info.AreaName
				}
				if info.Online > 0 {
					lp.room.Online = info.Online
				}
				lp.room.LiveStatus = info.LiveStatus
			}
			if hasProf {
				lp.room.UName = prof.Name
				if lp.room.Face == "" {
					lp.room.Face = prof.Avatar
				}
			}
			lp.following = following
		})
	}()
}

func (a *app) openBiliLiveDefault(ctx context.Context, rawURL string, opts media.StreamOptions, native bool) (players, error) {
	var pl players
	var err error
	if native {
		pl.live, err = media.OpenNativeWithOptions(ctx, rawURL, opts, false)
	} else {
		pl.live, err = media.OpenLiveWithOptions(ctx, rawURL, opts)
	}
	if err != nil {
		return players{}, err
	}
	stream := pl.live
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	newPlayer := newStreamPlayer
	if native {
		newPlayer = newNativePlayer
	}
	vp, err := newPlayer(stream, false)
	stop()
	if err == nil {
		pl.vp = vp
		err = ctx.Err()
	} else if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		pl.close()
		return players{}, err
	}
	return pl, nil
}

func (a *app) biliLoadLiveStream(lp *biliLivePlayer) {
	b := a.bili
	if b == nil || b.svc == nil || lp == nil || lp.room.RoomID <= 0 {
		return
	}
	lp.releaseStream()
	ctx, cancel := context.WithCancel(context.Background())
	lp.cancel = cancel
	lp.loading = true
	lp.errMsg = ""
	gen, roomID, qn, svc := lp.loadGen, lp.room.RoomID, lp.wantQN, b.svc
	native := a.win != nil && media.NativeAvailable
	openFn := a.openBiliStream
	if openFn == nil {
		openFn = a.openBiliLiveDefault
	}

	go func() {
		rctx, rcancel := context.WithTimeout(ctx, biliRequestTimeout)
		pb, err := svc.LivePlayURL(rctx, roomID, qn)
		rcancel()

		var pl players
		if err == nil {
			opts := media.StreamOptions{
				Headers: pb.MediaHeaders,
				Client:  svc.MediaClient(),
			}
			var lastErr error
			for i, u := range pb.URLs {
				if ctx.Err() != nil {
					lastErr = ctx.Err()
					break
				}
				attemptCtx := ctx
				var attemptCancel context.CancelFunc
				if i < len(pb.URLs)-1 {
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

		a.post(func() {
			if a.bili != b || b.live != lp || lp.loadGen != gen || ctx.Err() != nil {
				pl.close()
				cancel()
				return
			}
			lp.loading = false
			lp.cancel = nil
			cancel()
			if pb.Quality > 0 || len(pb.AcceptQualities) > 0 {
				lp.pb = pb
			}
			if err != nil {
				pl.close()
				lp.errMsg = err.Error()
				return
			}
			lp.pb = pb
			lp.pl = pl
			lp.errMsg = ""
			lp.paused = false
			volumeNow.Store(a.loudness())
			lp.pl.vp.Play()
			lp.applyVolume(a.loudness(), a.muted)
			if lp.pl.live != nil {
				lp.pl.live.Play()
			}
		})
	}()
}

func (a *app) biliConnectLiveWS(lp *biliLivePlayer) {
	b := a.bili
	if b == nil || b.svc == nil || lp == nil || lp.room.RoomID <= 0 {
		return
	}
	if lp.wsStop != nil {
		lp.wsStop()
		lp.wsStop = nil
	}
	lp.wsGen++
	gen, roomID, svc := lp.wsGen, lp.room.RoomID, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		stopFn, err := svc.LiveConnect(ctx, roomID, func(ev bili.LiveEvent) {
			a.post(func() {
				if a.bili != b || b.live != lp || lp.wsGen != gen {
					return
				}
				a.biliHandleLiveEvent(lp, ev)
			})
		})
		cancel()
		a.post(func() {
			if a.bili != b || b.live != lp || lp.wsGen != gen {
				if stopFn != nil {
					stopFn()
				}
				return
			}
			if err != nil {
				return
			}
			lp.wsStop = stopFn
			lp.wsOnline = true
		})
	}()
}

func (a *app) biliHandleLiveEvent(lp *biliLivePlayer, ev bili.LiveEvent) {
	if lp == nil {
		return
	}
	if ev.Kind == bili.LiveEventPopularity {
		if int64(ev.Popularity) > 0 {
			lp.room.Online = int64(ev.Popularity)
		}
		return
	}
	lp.msgSeq++
	at := time.Since(lp.startedAt)
	msg := biliLiveMsg{
		seq:      lp.msgSeq,
		kind:     ev.Kind,
		user:     ev.User,
		text:     ev.Text,
		giftName: ev.GiftName,
		giftNum:  ev.GiftNum,
		price:    ev.PriceCNY,
		at:       at,
	}
	lp.messages = append(lp.messages, msg)
	if len(lp.messages) > biliLiveMaxMessages {
		lp.messages = lp.messages[len(lp.messages)-biliLiveMaxMessages:]
	}
	if ev.Kind == bili.LiveEventDanmaku && ev.Text != "" {
		lp.screenDMs = append(lp.screenDMs, bili.Danmaku{
			ID:    lp.msgSeq,
			At:    at,
			Mode:  1,
			Color: ev.Color,
			Text:  ev.Text,
		})
		if len(lp.screenDMs) > biliLiveMaxMessages {
			lp.screenDMs = lp.screenDMs[len(lp.screenDMs)-biliLiveMaxMessages:]
		}
	}
}

func (a *app) biliSendLiveChat(lp *biliLivePlayer) {
	if !a.biliRequireLogin("登录后可发送直播弹幕") || lp == nil || lp.chatSending {
		return
	}
	text := strings.TrimSpace(lp.chatDraft)
	if text == "" {
		return
	}
	b := a.bili
	lp.chatSending = true
	roomID, svc := lp.room.RoomID, b.svc

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
		err := svc.SendLiveDanmaku(ctx, roomID, text)
		cancel()
		a.post(func() {
			if a.bili != b || b.live != lp {
				return
			}
			lp.chatSending = false
			if err != nil {
				a.toast = err.Error()
				return
			}
			lp.chatDraft = ""
			a.biliHandleLiveEvent(lp, bili.LiveEvent{
				Kind:  bili.LiveEventDanmaku,
				User:  biliFirstNonEmpty(b.account.Name, "我"),
				Text:  text,
				Color: 0xFFFFFF,
			})
		})
	}()
}

func (a *app) biliToggleLivePlay() {
	if a.bili == nil || a.bili.live == nil {
		return
	}
	lp := a.bili.live
	if lp.pl.vp == nil {
		return
	}
	lp.paused = !lp.paused
	if lp.paused {
		lp.pl.vp.Pause()
		if lp.pl.live != nil {
			lp.pl.live.Pause()
		}
	} else {
		volumeNow.Store(a.loudness())
		lp.pl.vp.Play()
		lp.applyVolume(a.loudness(), a.muted)
		if lp.pl.live != nil {
			lp.pl.live.Play()
		}
	}
}

// --- Live Lobby View ---

func (a *app) biliLiveLobbyView(c *ui.Context, b *biliApp) {
	if b.liveLobby == nil {
		b.liveLobby = newBiliLiveList()
	}
	l := b.liveLobby
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("bili-live-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "bilibili 直播").FontSize(17).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, "原生 HLS 直播流与实时弹幕互动").FontSize(12.5).TextColor(pal.faint).Grow(1).SingleLine()
		rb := ui.ButtonBase(c.Key("bili-live-refresh")).Height(30).PaddingX(12).Gap(5).Radius(6).
			AlignItems(ui.Center).FocusRing(false).Cursor(ui.CursorPointer).Label("换一换")
		rb.Background(onOff(rb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
		rb.Children(func() {
			refreshIcon(c, rb, 13, onOff(rb.Hovered(), pal.accent, pal.text))
			ui.Text(c, "换一换").FontSize(12.5).FontWeight(500).TextColor(onOff(rb.Hovered(), pal.accent, pal.text)).SingleLine()
		})
		if rb.Clicked() {
			a.biliLoadLiveLobby(true)
		}
	})
	a.biliLiveRoomGrid(c, b, "live-lobby", l, "暂无正在直播的房间", func() {
		a.biliLoadLiveLobby(false)
	}, func() {
		a.biliLoadLiveLobby(len(l.items) == 0)
	})
}

func (a *app) biliLiveRoomGrid(c *ui.Context, b *biliApp, key string, l *biliLiveList, emptyText string, onMore, onRetry func()) {
	if l == nil {
		return
	}
	w, _ := c.Size()
	inset := biliPageInset(w)
	inner := max(480, w-contentLeft-inset*2-barGutter)
	cols := max(3, min(5, int((inner+18)/(248+18))))
	nRows := 0
	if len(l.items) > 0 {
		nRows = (len(l.items) + cols - 1) / cols
	}
	totalRows := nRows + 1
	l.list.KeepOffset = true
	l.list.Key = func(row int) any {
		if row == nRows {
			return "live-foot"
		}
		return row
	}

	ui.List(c.Key("bili-live-grid:"+key), &l.list, totalRows, func(row int) {
		if row >= nRows-2 && l.hasMore && !l.loading && l.err == "" && onMore != nil {
			onMore()
		}
		if row == nRows {
			ui.Column(c.Key("blive-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				if l.err != "" {
					a.biliErrorBanner(c, key, l.err, onRetry)
					return
				}
				txt := ""
				switch {
				case l.loading:
					txt = "载入直播间中…"
				case l.loaded && len(l.items) == 0:
					txt = emptyText
				case l.loaded && !l.hasMore:
					txt = "没有更多直播间了"
				}
				if txt != "" {
					ui.Text(c, txt).FontSize(12.5).TextColor(pal.faint)
				}
			})
			return
		}
		start := row * cols
		ui.Row(c).Padding(0, barGutter+inset, 22, inset).Gap(18).AlignItems(ui.Start).Children(func() {
			for j := range cols {
				idx := start + j
				if idx < len(l.items) {
					a.biliLiveCard(c.Key(fmt.Sprintf("blc:%d:%d", idx, l.items[idx].RoomID)), b, l.items[idx]).Grow(1).Basis(0).MinWidth(0)
				} else {
					ui.Box(c).Grow(1).Basis(0).MinWidth(0)
				}
			}
		})
	}).Grow(1).Padding(6, 0, 0, 0)
}

func (a *app) biliLiveCard(c *ui.Context, b *biliApp, r bili.LiveRoom) ui.Element {
	return ui.Column(c).AlignItems(ui.Stretch).Gap(6).Children(func() {
		mainBtn := ui.ButtonBase(c.Key("blive-main")).Column().AlignItems(ui.Stretch).Justify(ui.Start).Gap(8).FocusRing(false).Label(r.Title)
		mainBtn.Children(func() {
			cover := ui.Box(c).AspectRatio(16.0/9.0).Radius(6).Clip().Background(pal.well).
				Border(1, onOff(mainBtn.Hovered(), pal.cardHoverBd, pal.cardBorder))
			cover.Children(func() {
				if bmp := b.img.getSized(bili.ResizeImageURL(r.Cover, 640, 360), coverEdge); bmp != nil {
					ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover).Transition(coverFade)
				}
				// Top-left LIVE pill
				ui.Row(c).Absolute().Top(6).Left(6).Padding(2, 6).Gap(4).Radius(4).AlignItems(ui.Center).Background(pal.accent).Children(func() {
					ui.Box(c).Size(5, 5).Radius(3).Background(white)
					ui.Text(c, "LIVE").FontSize(9.5).FontWeight(800).TextColor(white).SingleLine()
				})
				ui.Row(c).Absolute().Left(0).Right(0).Bottom(0).Padding(22, 8, 6, 8).Gap(8).AlignItems(ui.Center).
					Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.72), 180).Children(func() {
					if r.AreaName != "" {
						ui.Text(c, r.AreaName).FontSize(11).FontWeight(500).TextColor(white).SingleLine().Grow(1).Shrink(1).MinWidth(0)
					} else {
						ui.Spacer(c)
					}
					if r.Online > 0 {
						ui.Text(c, "人气 "+biliCount(r.Online)).FontSize(11).FontWeight(600).TextColor(white).SingleLine()
					}
				})
			})
			ui.Box(c).Height(38).Children(func() {
				ui.Text(c, r.Title).FontSize(14).FontWeight(500).
					TextColor(onOff(mainBtn.Hovered(), pal.accent, pal.strong)).MaxLines(2)
			})
		})
		if mainBtn.Clicked() {
			a.biliOpenLive(r)
		}

		upBtn := ui.ButtonBase(c.Key("blive-up")).Row().Gap(6).AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label(r.UName)
		upBtn.Children(func() {
			a.biliAvatar(c, b, r.Face, r.UName, 18)
			ui.Text(c, r.UName).FontSize(12).TextColor(onOff(upBtn.Hovered(), pal.accent, pal.faint)).SingleLine().Grow(1).Shrink(1).MinWidth(0)
		})
		if upBtn.Clicked() {
			if r.UID > 0 {
				a.biliOpenSpace(r.UID, r.UName, r.Face)
			} else {
				a.biliOpenLive(r)
			}
		}
	})
}

// --- Authentic live.bilibili.com Two-Column Live Room ---

func (a *app) biliLivePlayerView(c *ui.Context, b *biliApp, p *biliPage) {
	lp := b.live
	if lp == nil {
		lp = &biliLivePlayer{room: p.live, startedAt: time.Now()}
		b.live = lp
	}
	winW, _ := c.Size()
	if !lp.drawerInit {
		lp.drawerOpen = winW >= biliDrawerDefaultMinW
		lp.drawerInit = true
	}

	if a.theater {
		row := ui.Row(c.Key("bili-live-row")).Grow(1).AlignItems(ui.Stretch)
		row.Children(func() {
			a.biliLiveStage(c, b, lp, false)
			if lp.drawerOpen {
				a.theaterSide(c, "bili-live-theater-drawer", 332, func() { a.biliLiveDrawer(c, b, lp, true) })
			}
		})
		return
	}

	inset := biliPageInset(winW)
	ui.Row(c.Key("bili-live-row")).Grow(1).MinHeight(0).Padding(6, inset, 16, inset).Gap(16).AlignItems(ui.Stretch).Children(func() {
		// Left Main Column: Anchor Header Card directly above 16:9 Live Video Stage
		ui.Column(c.Key("bili-live-main")).Grow(1).MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			a.biliLiveHeaderBar(c, b, lp)
			a.biliLiveStage(c, b, lp, true)
		})
		// Right Chat Sidebar: 直播互动
		if lp.drawerOpen {
			a.biliLiveDrawer(c, b, lp, false)
		}
	})
}

func (a *app) biliLiveFollowButton(c *ui.Context, b *biliApp, lp *biliLivePlayer) {
	if lp.room.UID <= 0 {
		return
	}
	lbl := onOff(lp.following, "已关注", "+ 关注")
	fb := ui.ButtonBase(c.Key("blive-follow")).Height(30).PaddingX(14).Radius(6).Center().FocusRing(false).Disabled(lp.followBusy).Label(lbl)
	if lp.following {
		fb.Background(onOff(fb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.hairline)
	} else {
		fb.Background(onOff(fb.Hovered(), pal.accent.Alpha(0.88), pal.accent))
	}
	fb.Children(func() {
		ui.Text(c, lbl).FontSize(12.5).FontWeight(600).TextColor(onOff(lp.following, pal.muted, white)).SingleLine()
	})
	if fb.Clicked() {
		if a.biliRequireLogin("请先扫码登录 B 站账号") {
			target := !lp.following
			lp.followBusy = true
			uid, svc := lp.room.UID, b.svc
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), biliRequestTimeout)
				err := svc.FollowAuthor(ctx, uid, target)
				cancel()
				a.post(func() {
					if a.bili != b || b.live != lp {
						return
					}
					lp.followBusy = false
					if err != nil {
						a.toast = err.Error()
						return
					}
					lp.following = target
				})
			}()
		}
	}
}

func (a *app) biliLiveHeaderBar(c *ui.Context, b *biliApp, lp *biliLivePlayer) {
	ui.Row(c.Key("bili-live-head-bar")).Padding(12, 16).Gap(12).Radius(8, 8, 0, 0).AlignItems(ui.Center).
		Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
		avBtn := ui.ButtonBase(c.Key("blive-head-avatar")).FocusRing(false).Label(biliFirstNonEmpty(lp.room.UName, "主播"))
		avBtn.Children(func() {
			a.biliAvatar(c, b, lp.room.Face, lp.room.UName, 44)
		})
		if avBtn.Clicked() && lp.room.UID > 0 {
			a.biliOpenSpace(lp.room.UID, lp.room.UName, lp.room.Face)
		}

		ui.Column(c).Gap(4).Grow(1).Shrink(1).MinWidth(0).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Row(c).Height(20).PaddingX(7).Gap(4).Radius(4).AlignItems(ui.Center).Background(pal.accent).Children(func() {
					ui.Box(c).Size(5, 5).Radius(3).Background(white)
					ui.Text(c, "直播中").FontSize(10.5).FontWeight(700).TextColor(white).SingleLine()
				})
				ui.Text(c, biliFirstNonEmpty(lp.room.Title, fmt.Sprintf("直播间 %d", lp.room.RoomID))).FontSize(16.5).FontWeight(700).
					TextColor(pal.strong).SingleLine().Grow(1).Shrink(1).MinWidth(0)
			})
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				upBtn := ui.ButtonBase(c.Key("blive-open-space")).Row().Gap(4).AlignItems(ui.Center).FocusRing(false).Label(biliFirstNonEmpty(lp.room.UName, "主播"))
				upBtn.Children(func() {
					ui.Text(c, biliFirstNonEmpty(lp.room.UName, fmt.Sprintf("房间 %d", lp.room.RoomID))).FontSize(12.5).FontWeight(500).
						TextColor(onOff(upBtn.Hovered(), pal.accent, pal.text)).SingleLine()
				})
				if upBtn.Clicked() && lp.room.UID > 0 {
					a.biliOpenSpace(lp.room.UID, lp.room.UName, lp.room.Face)
				}
				if lp.room.AreaName != "" {
					ui.Row(c).Height(19).PaddingX(6).Radius(4).AlignItems(ui.Center).Background(pal.pillBg).Children(func() {
						ui.Text(c, lp.room.AreaName).FontSize(11).TextColor(pal.muted).SingleLine()
					})
				}
				ui.Text(c, "人气 "+biliCount(lp.room.Online)).FontSize(12).TextColor(pal.faint).SingleLine()
			})
		})

		a.biliLiveFollowButton(c, b, lp)
		if !lp.drawerOpen {
			sb := ui.ButtonBase(c.Key("blive-open-chat")).Height(30).PaddingX(10).Radius(6).Center().FocusRing(false).Label("展开互动")
			sb.Background(onOff(sb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder).Children(func() {
				ui.Text(c, "展开互动").FontSize(12).FontWeight(500).TextColor(pal.text).SingleLine()
			})
			if sb.Clicked() {
				lp.drawerOpen = true
			}
		}
	})
}

func (a *app) biliLiveStage(c *ui.Context, b *biliApp, lp *biliLivePlayer, attachHeader bool) {
	radius := float32(8)
	if a.theater && !lp.drawerOpen {
		radius = 0
	}
	box := ui.Box(c.Key("bili-live-stage")).Grow(1).MinHeight(240).Clip().Background(ui.RGB(0, 0, 0))
	if attachHeader && !a.theater {
		box.Radius(0, 0, 8, 8)
	} else {
		box.Radius(radius)
	}
	if nativePlayer(lp.pl.vp) {
		box.Background(ui.Color{})
	}
	box.Children(func() {
		picture := ui.Box(c.Key("bili-live-pic")).Absolute().Top(0).Left(0).Right(0).Bottom(0).HandleInput(func(ev ui.InputEvent) bool {
			if ev.Kind == ui.InputPointerDown && ev.Button == 0 {
				return true
			}
			if ev.Kind == ui.InputPointerUp && !ev.Canceled && ev.Button == 0 {
				a.biliToggleLivePlay()
				return true
			}
			return false
		})

		bounds := box.Bounds()
		now := c.Now()
		px, py, over := box.PointerPosition()
		overBar := over && bounds.H > 0 && py >= bounds.H-64
		pinned := lp.paused || lp.loading || lp.errMsg != "" || lp.qualityOpen || lp.volumeOpen || lp.dmSettingsOpen || overBar
		wantControls, hideIn := lp.hud.want(fmt.Sprintf("live:%d", lp.room.RoomID), now, px, py, over, pinned)
		if hideIn > 0 {
			c.After(hideIn)
		}
		alpha := box.AnimateTo("bili-live-ctrl-alpha", onOff(wantControls, float32(1), float32(0)), ui.Animation{Duration: 200 * time.Millisecond})

		picture.Children(func() {
			if lp.pl.vp != nil {
				a.mainVideo.video(c, lp.pl.vp, true, ui.Element{}, radius).Fill().Fit(ui.Contain)
			}
			if !videoPictureReady(lp.pl.vp) && b != nil && b.img != nil && lp.room.Cover != "" {
				ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGB(0, 0, 0)).PassThrough().Children(func() {
					if bmp := b.img.get(bili.ResizeImageURL(lp.room.Cover, 960, 540)); bmp != nil {
						ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Contain).PassThrough()
					}
				})
			}
		})

		// Real-time GPU flying danmaku overlay from live WebSocket!
		if !a.clear {
			a.danmakuLayer(c, "bili-live-dm-layer", !lp.paused, func(w, h float32, late time.Duration, pt dmPointer) ([]dmFlying, time.Duration) {
				if overBar {
					pt = dmPointer{}
				}
				t := time.Since(lp.startedAt) - late
				return flyDanmakuArea(a, &lp.dm, lp.screenDMs, func(d bili.Danmaku) dy.Danmaku {
					return dy.Danmaku{At: d.At, Text: d.Text}
				}, t, w, h, pt)
			})
		}
		if lp.pl.vp != nil && !lp.paused {
			c.After(500 * time.Millisecond)
		}

		// Error / loading overlay
		errMsg := lp.errMsg
		if errMsg == "" && lp.pl.vp != nil && lp.pl.vp.Err() != nil && !errors.Is(lp.pl.vp.Err(), io.EOF) {
			errMsg = lp.pl.vp.Err().Error()
		}
		if errMsg != "" {
			ui.Column(c.Key("bili-live-err")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().Padding(24).Children(func() {
				a.biliErrorBanner(c, "live-player", errMsg, func() { a.biliLoadLiveStream(lp) })
			})
		} else if lp.loading {
			ui.Column(c.Key("bili-live-loading")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().Children(func() {
				ui.Row(c).Padding(10, 16).Radius(10).Background(ui.RGBA(0, 0, 0, 0.62)).PassThrough().Children(func() {
					ui.Text(c, "正在连接 B 站直播流…").FontSize(13).TextColor(white).PassThrough()
				})
			})
		}

		// Top HUD (only in theater / fullscreen; normal mode shows Anchor Header Bar above video)
		if !a.clear && (a.theater || a.fullScreen()) && (alpha > 0.01 || wantControls) {
			padL, padR := a.windowButtonsInset(c, 16)
			topHUD := ui.Row(c.Key("bili-live-top")).Absolute().Top(0).Left(0).Right(0).Padding(14, padR, 28, padL).Gap(10).
				AlignItems(ui.Center).Opacity(alpha).Gradient(ui.RGBA(0, 0, 0, 0.56), ui.RGBA(0, 0, 0, 0), 180)
			if !wantControls {
				topHUD.PassThrough()
			}
			topHUD.Children(func() {
				ui.Row(c).Height(22).PaddingX(7).Gap(5).Radius(11).AlignItems(ui.Center).Background(pal.accent).Children(func() {
					ui.Box(c).Size(6, 6).Radius(3).Background(white)
					ui.Text(c, "直播中").FontSize(11).FontWeight(700).TextColor(white).SingleLine()
				})
				ui.Text(c, lp.room.Title).FontSize(15).FontWeight(700).TextColor(white).SingleLine().Shrink(1).MinWidth(0)
				if lp.room.AreaName != "" {
					ui.Text(c, lp.room.AreaName).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.78)).SingleLine()
				}
			})
		}

		// Bottom live control bar
		if alpha > 0.01 || wantControls {
			bar := ui.Row(c.Key("bili-live-controls")).Absolute().Left(0).Right(0).Bottom(0).Height(48).PaddingX(12).Gap(6).
				AlignItems(ui.Center).Opacity(alpha).Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.68), 180)
			if !wantControls {
				bar.PassThrough()
			}
			show := fitBar(bounds.W-a.fitWidth(c, lp.pl.vp, bounds.W), biliLiveBarBase, []float32{
				biliLiveBarDrawer: 63, biliLiveBarDanmaku: 38, biliLiveBarQuality: 82, biliLiveBarReload: 37, biliLiveBarDanmakuSet: 36, biliLiveBarClear: 75,
			})
			bar.Children(func() {
				if iconButton(c.Key("blive-toggle"), onOff(lp.paused, iconPlay, iconPause), 16, white, onOff(lp.paused, "继续", "暂停")).Clicked() {
					a.biliToggleLivePlay()
				}
				if show[biliLiveBarReload] && iconButton(c.Key("blive-reload"), iconRefresh, 15, white, "刷新直播流").Clicked() {
					a.biliLoadLiveStream(lp)
				}
				if show[biliLiveBarDanmaku] && chip(c.Key("blive-dm"), "弹", !a.dmOff).Clicked() {
					a.dmOff = !a.dmOff
				}
				if show[biliLiveBarDanmakuSet] {
					a.danmakuSettingsButton(c, "blive-dm-set", &lp.dmSettingsOpen, func() {
						lp.qualityOpen, lp.volumeOpen = false, false
					})
				}
				ui.Box(c).Grow(1)
				if show[biliLiveBarClear] && toggleChip(c.Key("blive-clear"), "清屏", a.clear).Clicked() {
					a.clear = !a.clear
				}
				if show[biliLiveBarQuality] { // Live quality selector
					qLabel := biliFirstNonEmpty(lp.pb.QualityLabel, "画质")
					qBtn := chip(c.Key("blive-q"), qLabel, lp.pb.Quality > 0)
					if qBtn.Clicked() {
						lp.qualityOpen = !lp.qualityOpen
						if lp.qualityOpen {
							lp.volumeOpen, lp.dmSettingsOpen = false, false
						}
					}
					barMenu(c, "blive-q-menu", qBtn, &lp.qualityOpen, 112, func() {
						for _, opt := range lp.pb.AcceptQualities {
							if choice(c, opt.Label, opt.QN == lp.pb.Quality).Clicked() {
								lp.qualityOpen = false
								lp.wantQN = opt.QN
								a.toast = "直播清晰度：" + opt.Label
								a.biliLoadLiveStream(lp)
							}
						}
					})
				}
				// Volume slider popover (consistent with VOD player)
				a.biliLiveVolumeButton(c, lp)
				a.fitButton(c, "blive-fit", lp.pl.vp, bounds.W)
				if iconButton(c.Key("blive-theater"), onOff(a.theater && !a.fullScreen(), iconUnfill, iconFillWindow), 16, white, "网页全屏").Clicked() {
					a.toggleTheater()
				}
				full := a.fullScreen()
				if iconButton(c.Key("blive-full"), onOff(full, iconShrink, iconExpand), 16, white, "全屏").Clicked() {
					a.toggleFullScreen()
				}
				if show[biliLiveBarDrawer] && chip(c.Key("blive-drawer-toggle"), onOff(lp.drawerOpen, "收起栏", "展开栏"), lp.drawerOpen).Label("切换侧栏").Clicked() {
					lp.drawerOpen = !lp.drawerOpen
				}
			})
		}
	})
}

// The items of the live bar that give way when it is too narrow, as
// biliBarNav's: in this order, the first kept longest. Play, the volume,
// 网页全屏 and 全屏 always show.
const (
	biliLiveBarDrawer = iota
	biliLiveBarDanmaku
	biliLiveBarQuality
	biliLiveBarReload
	biliLiveBarDanmakuSet
	biliLiveBarClear
)

// biliLiveBarBase is what the live bar always shows: padding, play, volume,
// the two fills, gaps, the least room between.
const biliLiveBarBase = 24 + 32 + 33 + 32 + 32 + 4*6 + 8

func (a *app) biliLiveVolumeButton(c *ui.Context, lp *biliLivePlayer) {
	icon := iconVolume
	if a.muted || a.volume == 0 {
		icon = iconMuted
	}
	btn := iconButton(c.Key("blive-volume"), icon, 17, white, "音量")
	if btn.Clicked() {
		lp.volumeOpen = !lp.volumeOpen
		if lp.volumeOpen {
			lp.qualityOpen, lp.dmSettingsOpen = false, false
		}
	}
	barMenu(c, "blive-volume-menu", btn, &lp.volumeOpen, 48, func() {
		ui.Text(c, fmt.Sprint(int(math.Round(a.loudness()*100)))).FontSize(12).TextColor(vid.text).AlignSelf(ui.Center).Margin(4, 0)
		const knob, track = 14, 4
		v := a.volume
		if a.muted {
			v = 0
		}
		sl := ui.SliderBase(c.Key("blive-volume-slider"), &v, 0, 1).Vertical().Size(knob+12, 110).PaddingY(knob / 2).Step(0.01).
			AlignSelf(ui.Center).FocusRing(false).Label("音量大小")
		if sl.Changed() {
			a.setVolume(v, false)
			lp.applyVolume(a.loudness(), a.muted)
		}
		sl.Draw(func(p *ui.Painter, r ui.Rect) {
			top, foot := r.Y+knob/2, r.Y+r.H-knob/2
			x := r.X + (r.W-track)/2
			y := foot - (foot-top)*float32(v)
			p.Fill(ui.Rect{X: x, Y: top - track/2, W: track, H: foot - top + track}, ui.RGBA(255, 255, 255, 0.2), track/2)
			p.Fill(ui.Rect{X: x, Y: y, W: track, H: foot - y + track/2}, pal.accent, track/2)
			p.Fill(ui.Rect{X: r.X + (r.W-knob)/2, Y: y - knob/2, W: knob, H: knob}, white, knob/2)
		})
		m := iconButton(c.Key("blive-mute"), onOff(a.muted, iconMuted, iconVolume), 15, vid.text, onOff(a.muted, "取消静音", "静音")).AlignSelf(ui.Center)
		if m.Clicked() {
			if a.volume == 0 {
				a.volume = 0.5
			}
			a.setVolume(a.volume, !a.muted)
			lp.applyVolume(a.loudness(), a.muted)
		}
	})
}

func (a *app) biliLiveDrawer(c *ui.Context, b *biliApp, lp *biliLivePlayer, showAnchor bool) {
	ui.Column(c.Key("bili-live-drawer")).Width(332).Radius(8).Clip().Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
		// Panel header: 直播互动 (or anchor summary in theater mode)
		if showAnchor {
			ui.Row(c.Key("bili-live-head")).Padding(12, 14).Gap(10).AlignItems(ui.Center).Children(func() {
				upBtn := ui.ButtonBase(c.Key("blive-open-space")).Row().Grow(1).Shrink(1).MinWidth(0).Gap(10).
					AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label(biliFirstNonEmpty(lp.room.UName, "主播"))
				upBtn.Children(func() {
					a.biliAvatar(c, b, lp.room.Face, lp.room.UName, 34)
					ui.Column(c).Gap(2).Grow(1).Shrink(1).MinWidth(0).Children(func() {
						ui.Text(c, biliFirstNonEmpty(lp.room.UName, fmt.Sprintf("房间 %d", lp.room.RoomID))).FontSize(13.5).FontWeight(700).TextColor(pal.strong).SingleLine()
						meta := fmt.Sprintf("人气 %s", biliCount(lp.room.Online))
						if lp.wsOnline {
							meta += " · 弹幕已连接"
						}
						ui.Text(c, meta).FontSize(11).TextColor(pal.faint).SingleLine()
					})
				})
				if upBtn.Clicked() && lp.room.UID > 0 {
					a.biliOpenSpace(lp.room.UID, lp.room.UName, lp.room.Face)
				}
				a.biliLiveFollowButton(c, b, lp)
			})
		} else {
			ui.Row(c.Key("bili-live-chat-head")).Height(44).PaddingX(14).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "直播互动").FontSize(14).FontWeight(700).TextColor(pal.strong).SingleLine()
				dotColor := pal.faint
				statusText := "连接中…"
				if lp.wsOnline {
					dotColor = ui.Hex("#59ca73")
					statusText = "弹幕已连接"
				}
				ui.Box(c).Size(6, 6).Radius(3).Background(dotColor)
				ui.Text(c, statusText).FontSize(11.5).TextColor(pal.faint).SingleLine()
				ui.Spacer(c)
				if iconButton(c.Key("blive-drawer-close"), iconClose, 14, pal.muted, "收起互动栏").Clicked() {
					lp.drawerOpen = false
				}
			})
		}
		ui.Box(c).Height(1).Background(pal.hairline)

		// Live chat list
		if len(lp.messages) == 0 {
			ui.Column(c).Grow(1).Center().Padding(20).Children(func() {
				ui.Text(c, onOff(lp.wsOnline, "等待直播间实时弹幕…", "正在连接直播弹幕服务器…")).FontSize(12.5).TextColor(pal.faint)
			})
		} else {
			lp.chatList.FollowEnd = true
			lp.chatList.KeepOffset = false
			lp.chatList.Key = func(row int) any { return lp.messages[row].seq }
			ui.List(c.Key("bili-live-chat-list"), &lp.chatList, len(lp.messages), func(row int) {
				m := lp.messages[row]
				ui.Box(c).Padding(4, 14).Children(func() {
					switch m.kind {
					case bili.LiveEventSuperChat:
						ui.Column(c).Padding(8, 10).Gap(3).Radius(8).Background(ui.Hex("#ffb020").Alpha(0.18)).Border(1, ui.Hex("#ffb020").Alpha(0.5)).Children(func() {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								ui.Text(c, m.user).FontSize(12).FontWeight(700).TextColor(pal.strong).SingleLine().Grow(1)
								ui.Text(c, fmt.Sprintf("SC ¥%.0f", m.price)).FontSize(11).FontWeight(700).TextColor(ui.Hex("#ffb020")).SingleLine()
							})
							ui.Text(c, m.text).FontSize(12.5).TextColor(pal.text).MaxLines(4)
						})
					case bili.LiveEventGift:
						ui.Row(c).Padding(5, 8).Radius(6).Background(pal.accent.Alpha(0.12)).Children(func() {
							ui.Text(c, fmt.Sprintf("%s 投喂了 %s ×%d", m.user, m.giftName, m.giftNum)).FontSize(12).FontWeight(600).TextColor(pal.accent).MaxLines(2)
						})
					case bili.LiveEventStatus, bili.LiveEventInteract:
						ui.Text(c, strings.TrimSpace(m.user+" "+m.text)).FontSize(11.5).TextColor(pal.faint).MaxLines(2)
					default:
						line := m.text
						if m.user != "" {
							line = m.user + "：" + m.text
						}
						ui.Text(c, line).FontSize(12.5).TextColor(pal.text).MaxLines(4)
					}
				})
			}).Grow(1)
		}

		ui.Box(c).Height(1).Background(pal.hairline)

		// Live chat composer (Bilibili pink send button)
		ui.Row(c.Key("bili-live-composer")).Padding(10, 12).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Row(c).Grow(1).MinWidth(0).Height(34).Radius(6).Clip().Background(pal.searchTint).Border(1, pal.searchBorder).AlignItems(ui.Center).Children(func() {
				in := ui.TextInputBase(c.Key("bili-live-input"), &lp.chatDraft).Bind(&lp.chatBox).Grow(1).MinWidth(0).
					Padding(0, 8, 0, 10).Placeholder("发一条直播弹幕…").FontSize(12.5).Label("直播弹幕输入框")
				if in.Submitted() {
					a.biliSendLiveChat(lp)
				}
			})
			disabled := lp.chatSending || strings.TrimSpace(lp.chatDraft) == ""
			sendBtn := ui.ButtonBase(c.Key("bili-live-send")).Height(34).PaddingX(14).Radius(6).Center().
				FocusRing(false).Disabled(disabled).Label("发送")
			if disabled {
				sendBtn.Background(pal.accent.Alpha(0.45))
			} else {
				sendBtn.Background(onOff(sendBtn.Hovered(), pal.accent.Alpha(0.88), pal.accent))
			}
			sendBtn.Children(func() {
				ui.Text(c, onOff(lp.chatSending, "…", "发送")).FontSize(12.5).FontWeight(600).TextColor(white).SingleLine()
			})
			if sendBtn.Clicked() {
				a.biliSendLiveChat(lp)
			}
		})
	})
}
