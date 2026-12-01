package app

import (
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/egoist/mygo/ui"
)

// The players' keys are Douyin's web player's, as its list under ? has them
// (2026-11). Each table is both what a player registers and what 设置 →
// 快捷键 lists.

// playerKey is a key of a player and what it does.
type playerKey struct {
	mods ui.Modifiers
	key  ui.Key
	name string // the key as 快捷键 lists it
	what string
	run  func(a *app, s *slot) // s is the short video showing, nil in 红果
}

// douyinKeys act on the short video showing, as its rail and bar do.
var douyinKeys = []playerKey{
	{0, ui.KeyZ, "Z", "点赞", func(a *app, s *slot) {
		if s.v.Live == nil && !s.liking {
			a.like(s)
		}
	}},
	{0, ui.KeyX, "X", "打开/关闭评论", func(a *app, s *slot) {
		switch {
		case s.v.Live != nil:
		case a.sheet != nil && !a.sheet.exit:
			a.closeSheet()
		default:
			a.comments(s)
		}
	}},
	{0, ui.KeyC, "C", "收藏", func(a *app, s *slot) {
		if s.v.Live == nil && !s.saving {
			a.collect(s)
		}
	}},
	{0, ui.KeyF, "F", "进入作者主页", func(a *app, s *slot) { a.openAuthor(a.cur(), s.v.Author, s.v.AuthorID) }},
	{0, ui.KeyG, "G", "关注/取消关注", func(a *app, s *slot) {
		a.toggleFollow(s.v.AuthorID, s.v.AuthorUID, s.v.Author, s.v.AuthorFollow)
	}},
	{0, ui.KeyL, "L", "稍后再看", func(a *app, s *slot) { a.toggleLater(s.v) }},
	{0, ui.KeyK, "K", "自动连播", func(a *app, _ *slot) {
		a.autoNext = !a.autoNext
		a.toast = onOff(a.autoNext, "已开启连播", "已关闭连播")
	}},
	{0, ui.KeyB, "B", "开启/关闭弹幕", func(a *app, s *slot) {
		a.dmOff = !a.dmOff
		if s.v.Live != nil {
			s.clearDanmaku()
		}
		a.toast = onOff(a.dmOff, "已关闭弹幕", "已开启弹幕")
	}},
	{0, ui.KeyP, "P", "推荐给朋友", func(a *app, _ *slot) {
		a.menuOpen, a.friendsOpen = false, true
	}},
	{0, ui.KeyV, "V", "分享", func(a *app, s *slot) { a.copyLink(s.v) }},
	{0, ui.KeyR, "R", "不感兴趣", func(a *app, s *slot) { a.notInterested(s) }},
}

// hgKeys act on the episode playing.
var hgKeys = []playerKey{
	{0, ui.KeyX, "X", "打开/关闭评论", func(a *app, _ *slot) { a.hgToggleComments(a.hg.player) }},
}

// windowKeys are both players'.
var windowKeys = []playerKey{
	{0, ui.KeyJ, "J", "清屏", func(a *app, _ *slot) { a.clear = !a.clear }},
	{0, ui.KeyH, "H", "全屏", func(a *app, _ *slot) { a.setFullScreen(!a.fullScreen()) }},
	{0, ui.KeyY, "Y", "网页全屏", func(a *app, _ *slot) { a.toggleTheater() }},
	{ui.Shift, ui.KeyEqual, "Shift + +", "增大音量", func(a *app, _ *slot) { a.nudgeVolume(0.1) }},
	{ui.Shift, ui.KeyMinus, "Shift + -", "减小音量", func(a *app, _ *slot) { a.nudgeVolume(-0.1) }},
}

// seekKeys are the keys the view and playerKeys take themselves, listed.
var seekKeys = []playerKey{
	{name: "↑ / ↓  或  W / S", what: "上一个/下一个（红果：上一集/下一集）"},
	{name: "空格", what: "播放/暂停"},
	{name: "←  或  A", what: "后退 5 秒，按住连续后退"},
	{name: "→  或  D", what: "前进 5 秒，按住 2 倍速播放"},
	{name: "?", what: "快捷键列表"},
}

// The window's own keys, which view registers, named as this OS has them.
var (
	pinKeyName        = onOff(runtime.GOOS == "darwin", "⌘⇧T", "Ctrl + Shift + T")
	seeThroughKeyName = onOff(runtime.GOOS == "darwin", "⌘⇧[ / ⌘⇧]", "Ctrl + Shift + [ / ]")
	appKeys           = []playerKey{
		{name: onOff(runtime.GOOS == "darwin", "⌘1 / ⌘2 / ⌘3 / ⌘4 / ⌘5 / ⌘6", "Ctrl + 1 / 2 / 3 / 4 / 5 / 6"), what: "切换抖音 / 红果短剧 / TikTok / 哔哩哔哩 / YouTube / 人人视频"},
		{name: pinKeyName, what: "窗口置顶"},
		{name: seeThroughKeyName, what: "置顶窗口和小窗更不透明 / 更透明（会先置顶）"},
	}
)

// keyGroups are the tables as 快捷键 lists them.
var keyGroups = []struct {
	title string
	keys  []playerKey
}{
	{"播放", append(append([]playerKey{}, seekKeys...), windowKeys...)},
	{"抖音 / TikTok", douyinKeys},
	{"红果短剧", hgKeys},
	{"窗口", appKeys},
}

// wasd are the letters Douyin's web player takes as the arrows, though its
// list under ? leaves them out.
var wasd = map[ui.Key]ui.Key{ui.KeyUp: ui.KeyW, ui.KeyLeft: ui.KeyA, ui.KeyDown: ui.KeyS, ui.KeyRight: ui.KeyD}

// onArrow runs f on arrow, and on its letter in wasd too when typing cannot
// take the letter.
func onArrow(c *ui.Context, arrow ui.Key, letters bool, f func()) {
	c.OnShortcut(0, arrow, f)
	if letters {
		c.OnShortcut(0, wasd[arrow], f)
	}
}

// boostRate is what a held → plays at.
const boostRate = 2

// forward is → (or D) held: let go of before the keyboard repeats it, the video
// goes on 5 s; held on, it plays at boostRate until let go of, as Douyin's.
type forward struct {
	held, boosted bool
	backAt        time.Time // ← held repeats a step back at most every backEvery
}

const backEvery = 200 * time.Millisecond

// rate is what the videos play at: the speed chosen, or boostRate while →
// is held.
func (a *app) rate() float64 {
	if a.fwd.boosted {
		return boostRate
	}
	return a.playSpeed()
}

// shownVideo is the short video the player shows, nil over covers.
func (a *app) shownVideo() *slot {
	if a.mode != modeDouyin && a.mode != modeTikTok || len(a.pages) == 0 {
		return nil
	}
	p := a.cur()
	if !p.plays() || p.idx >= len(p.list) {
		return nil
	}
	return p.list[p.idx]
}

// seekBy moves the video showing d on; nil without one that seeks.
func (a *app) seekBy() func(d time.Duration) {
	switch a.mode {
	case modeDouyin, modeTikTok:
		if s := a.shownVideo(); s != nil && s.v.Live == nil {
			return func(d time.Duration) { a.seek(s, s.at()+d) }
		}
	case modeHongguo:
		if a.hgPlaying() && a.hg.player != nil {
			hp := a.hg.player
			return func(d time.Duration) { a.hgSeek(hp, hp.at()+d) }
		}
	case modeYouTube:
		if a.ytPlaying() && a.yt.player != nil {
			return func(d time.Duration) { a.ytSeekRelative(d) }
		}
	case modeRenren:
		if a.rrPlaying() && a.rr.player != nil {
			return func(d time.Duration) { a.rrSeekRelative(d) }
		}
	case modeTVBox:
		if a.tvPlaying() && a.tv.player != nil {
			return func(d time.Duration) { a.tvSeekRelative(d) }
		}
	}
	return nil
}

// playerKeys registers the keys of the player showing unless blocked, as by
// a dialog or a text field, and ends a held → once it is let go of.
func (a *app) playerKeys(c *ui.Context, blocked bool) {
	seek := a.seekBy()
	if a.fwd.held && !c.KeyDown(ui.KeyRight) && !c.KeyDown(ui.KeyD) {
		switch {
		case a.fwd.boosted:
			a.fwd.boosted = false
			a.applyRate()
		case seek != nil:
			seek(5 * time.Second)
		}
		a.fwd.held = false
	}
	if blocked {
		return
	}
	var keys []playerKey
	s := a.shownVideo()
	switch {
	case a.hgPlaying() && a.hg.player != nil:
		keys = hgKeys
	case a.ytPlaying() && a.yt.player != nil:
		keys = nil
	case a.rrPlaying() && a.rr.player != nil:
		keys = nil
	case (a.tvPlaying() || a.tvLivePlaying()) && a.tv.player != nil:
		keys = nil
	case s != nil:
		keys = douyinKeys
	default:
		return
	}
	c.OnShortcut(ui.Shift, ui.KeySlash, func() { a.openSettings(settingsKeys) })
	for _, table := range [][]playerKey{keys, windowKeys} {
		for _, k := range table {
			c.OnShortcut(k.mods, k.key, func() {
				if !c.ShortcutRepeated() {
					k.run(a, s)
				}
			})
		}
	}
	if seek == nil {
		return
	}
	onArrow(c, ui.KeyLeft, true, func() {
		if now := time.Now(); !c.ShortcutRepeated() || now.Sub(a.fwd.backAt) >= backEvery {
			a.fwd.backAt = now
			seek(-5 * time.Second)
		}
	})
	onArrow(c, ui.KeyRight, true, func() {
		switch {
		case !c.ShortcutRepeated():
			a.fwd.held = true
		case a.fwd.held && !a.fwd.boosted:
			a.fwd.boosted = true
			a.applyRate()
		}
	})
}

// boostBadge shows over the video while a held → plays it at boostRate.
func (a *app) boostBadge(c *ui.Context) {
	if !a.fwd.boosted {
		return
	}
	ui.Row(c.Key("boost")).Absolute().Top(18).Left(0).Right(0).Justify(ui.Center).PassThrough().Children(func() {
		ui.Row(c).Height(30).PaddingX(14).Radius(15).AlignItems(ui.Center).Background(ui.RGBA(0, 0, 0, 0.55)).Children(func() {
			ui.Text(c, fmt.Sprintf("%g 倍速播放中 ▸▸", float64(boostRate))).FontSize(13).FontWeight(600).TextColor(white)
		})
	})
}

// nudgeVolume turns the sound up or down by d, unmuted.
func (a *app) nudgeVolume(d float64) {
	a.setVolume(a.loudness()+d, false)
	a.toast = fmt.Sprintf("音量 %d%%", int(math.Round(a.loudness()*100)))
}

// toggleTheater fills the window with the video (网页全屏), or not; out of
// full screen either way.
func (a *app) toggleTheater() {
	if a.fullScreen() {
		a.win.SetFullScreen(false)
	}
	a.theater = !a.theater || a.fullScreen()
}
