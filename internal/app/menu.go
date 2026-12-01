package app

import (
	"time"

	"github.com/egoist/mygo/ui"
)

// The video's right-click menu, as Douyin's player has one: the bar's and the
// rail's actions in one place, each with the key that already does it, and the
// two that have no key (推荐给朋友, 下载视频). It fades in at the pointer and
// out again, and a press anywhere else puts it away (2026-12-02).

const (
	menuW    = 212
	menuRowH = 34
	menuPad  = 6
)

// menuFade is the menu's way in and out: both ends gentle, no jolt.
var menuFade = ui.Animation{Duration: 140 * time.Millisecond, Ease: func(x float32) float32 { return x * x * (3 - 2*x) }}

// menuItem is one row of the menu: what it does, what it is called, the key
// that does it from the keyboard ("" for none), and whether it can be done.
type menuItemDef struct {
	key   string
	icon  *ui.SVG
	label string
	hint  string
	do    func()
	off   bool
}

// openVideoMenu asks for the menu at x, y, in the picture's own coordinates.
func (a *app) openVideoMenu(x, y float32) {
	a.menuX, a.menuY, a.menuOpen = x, y, true
	a.friendsOpen = false
}

// closeVideoMenu puts the menu and the card 推荐给朋友 opens away.
func (a *app) closeVideoMenu() {
	a.menuOpen, a.friendsOpen = false, false
}

// videoMenu builds the menu over the picture: a scrim that takes the press
// that closes it, and the menu itself at the place it was asked for. Both are
// mounted whether or not they show, so that the fade has a node to run on
// rather than a value that snaps (the comment panel's lesson, 2026-12-02).
func (a *app) videoMenu(c *ui.Context, host ui.Element, s *slot) {
	open := a.menuOpen
	target := float32(0)
	if open {
		target = 1
	}
	o := host.AnimateTo("menu-fade", target, menuFade)
	bounds := host.Bounds()
	if !open && o <= 0.004 { // gone: nothing to draw, nothing to take a press
		return
	}
	bw, bh := bounds.W, bounds.H
	if bw <= 0 || bh <= 0 {
		return
	}
	items := a.videoMenuItems(s)
	ph := float32(menuPad*2+menuRowH*len(items)) + 2*float32(menuPad) + 9 // the rows, their padding, and the divider's room
	x := min(max(a.menuX, 8), max(bw-menuW-8, 8))
	y := min(max(a.menuY, 8), max(bh-ph-8, 8))

	// The scrim is there while the menu is, and only then: one still fading
	// out must not take the press that opens the menu again.
	if open {
		scrim := ui.Box(c.Key("menu-scrim")).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGBA(0, 0, 0, 0.02))
		scrim.HandleInput(func(ev ui.InputEvent) bool {
			if ev.Kind != ui.InputPointerDown || !a.menuOpen {
				return false
			}
			a.closeVideoMenu()
			a.redraw()
			return true
		})
	}

	panel := ui.Column(c.Key("video-menu")).Absolute().Left(x).Top(y).Width(menuW).Padding(menuPad).Gap(1).
		Radius(12).Background(ui.Hex("#22232a")).Border(0.5, ui.RGBA(255, 255, 255, 0.13)).
		Shadow(0, 16, 40, -8, ui.RGBA(0, 0, 0, 0.5)).ZIndex(90).Role(ui.RoleMenu).Label("视频菜单")
	panel.Opacity(o).Translate(0, (1-o)*6)
	if !a.menuOpen { // gone or going: the pointer belongs to the video under it
		panel.PassThrough()
	}
	if !open && o <= 0.02 { // faded: its rows stop taking the pointer with it
		return
	}
	panel.Children(func() {
		for i, it := range items {
			if i == len(items)-1 { // the divider before 下载视频
				ui.Box(c.Key("menu-sep")).Height(1).Margin(5, 6).Background(ui.RGBA(255, 255, 255, 0.09))
			}
			if videoMenuRow(c, it) {
				a.menuOpen = false // the menu goes; 推荐给朋友 keeps the card it opens
				it.do()
				a.redraw()
			}
		}
	})
}

// videoMenuItems is what the menu offers for s, as things stand: 赞 becomes
// 取消赞 for a video already liked, and what cannot be done now says so by
// being greyed.
func (a *app) videoMenuItems(s *slot) []menuItemDef {
	live := s.v.Live != nil
	liked := s.v.Liked
	like := "赞"
	if liked {
		like = "取消赞"
	}
	items := []menuItemDef{
		{key: "clear", icon: iconScreen, label: onOff(a.clear, "退出清屏", "清屏"), hint: "J", do: func() {
			a.clear = !a.clear
			a.redraw()
		}},
		{key: "comments", icon: iconComment, label: "评论", hint: "X", do: func() {
			if a.sheet != nil && !a.sheet.exit {
				a.closeSheet()
			} else {
				a.comments(s)
			}
		}},
		{key: "like", icon: onOffSVG(liked, iconHeartFill, iconHeart), label: like, hint: "Z", off: live || s.liking, do: func() { a.like(s) }},
		{key: "author", icon: iconUser, label: "进入作者主页", hint: "F", off: s.v.AuthorID == "", do: func() {
			a.openAuthor(a.cur(), s.v.Author, s.v.AuthorID)
		}},
		{key: "friend", icon: iconFriends, label: "推荐给朋友", hint: "P", do: func() {
			a.friendsOpen = true
		}},
		{key: "share", icon: iconLink, label: "分享", hint: "V", do: func() { a.copyLink(s.v) }},
		{key: "dislike", icon: iconHide, label: "不感兴趣", hint: "R", do: func() { a.notInterested(s) }},
		{key: "download", icon: iconDownload, label: "下载视频", off: live || s.vp == nil || s.saved == "保存中…", do: func() { a.save(s) }},
	}
	return items
}

// videoMenuRow draws one row of the menu, and reports a press on it.
func videoMenuRow(c *ui.Context, it menuItemDef) bool {
	label := it.label
	if it.hint != "" {
		label += " (" + it.hint + ")"
	}
	b := ui.ButtonBase(c.Key("menu:" + it.key)).Height(menuRowH).PaddingX(10).Gap(10).Radius(8).
		Row().AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Role(ui.RoleMenuItem).Label(label).
		Cursor(ui.CursorPointer)
	switch {
	case it.off:
		b.Disabled(true).Opacity(0.36)
	case b.Hovered() || b.FocusVisible():
		b.Background(ui.RGBA(255, 255, 255, 0.09))
	}
	color := ui.Hex("#eceef2")
	if it.off {
		color = ui.Hex("#8b8f98")
	}
	b.Children(func() {
		ui.Icon(c, it.icon).Size(15, 15).TextColor(color)
		ui.Text(c, it.label).FontSize(13.5).TextColor(color).SingleLine().Grow(1).Shrink(1).MinWidth(0)
		if it.hint != "" {
			ui.Text(c, it.hint).FontSize(11.5).TextColor(ui.Hex("#7c8088"))
		}
	})
	return !it.off && b.Clicked()
}

// onOffSVG is a for on, b for off: the menu's heart, filled once liked.
func onOffSVG(on bool, a, b *ui.SVG) *ui.SVG {
	if on {
		return a
	}
	return b
}

// friendsCard is 推荐给朋友: the share panel's list of the accounts the user
// follows, over the picture rather than at a rail button, since the menu it
// comes from is not anchored to one. It fades in and out like the menu, and
// a press on the scrim or Escape puts it away (2026-12-02).
func (a *app) friendsCard(c *ui.Context, host ui.Element, s *slot) {
	open := a.friendsOpen
	target := float32(0)
	if open {
		target = 1
	}
	o := host.AnimateTo("friends-fade", target, menuFade)
	bounds := host.Bounds()
	if !open && o <= 0.004 {
		return
	}
	bw, bh := bounds.W, bounds.H
	if bw <= 0 || bh <= 0 {
		return
	}
	const w = 320
	h := min(bh-120, 420)
	if h < 200 {
		return
	}
	card := ui.Column(c.Key("friends-card")).Absolute().Right(20).Top(max((bh-h)/2, 40)).Width(w).Height(h).
		Radius(14).Clip().Background(ui.Hex("#252632")).Border(0.5, ui.RGBA(255, 255, 255, 0.12)).
		Shadow(0, 18, 44, -10, ui.RGBA(0, 0, 0, 0.55)).ZIndex(91).Role(ui.RoleDialog).Label("推荐给朋友")
	card.Opacity(o).Translate((1-o)*10, 0)
	if !a.friendsOpen {
		card.PassThrough()
	}
	if !open && o <= 0.02 {
		return
	}
	card.Children(func() {
		ui.Row(c).Height(44).Padding(0, 12).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, iconFriends).Size(16, 16).TextColor(ui.Hex("#eceef2"))
			ui.Text(c, "推荐给朋友").FontSize(14).FontWeight(600).TextColor(ui.Hex("#eceef2")).Grow(1)
			b := ui.ButtonBase(c.Key("friends-close")).Size(26, 26).Radius(13).Center().FocusRing(false).Label("关闭")
			b.Background(onOff(b.Hovered(), ui.RGBA(255, 255, 255, 0.1), ui.RGBA(0, 0, 0, 0))).Children(func() {
				ui.Icon(c, iconClose).Size(14, 14).TextColor(ui.Hex("#b9bcc4"))
			})
			if b.Clicked() {
				a.friendsOpen = false
				a.redraw()
			}
		})
		ui.Box(c).Height(0.5).Background(ui.RGBA(255, 255, 255, 0.1))
		ui.Column(c).Grow(1).MinHeight(0).Padding(0, 0, 8, 0).Children(func() {
			a.shareBody(c, s, false)
		})
	})
}
