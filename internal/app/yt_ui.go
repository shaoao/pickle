package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/yt"
)

// ytView renders MyYouTube with the app's floating glass left Dock, clean top
// bar, responsive 16:9 video feeds, channel pages, and native 16:9 watch page.
func (a *app) ytView(c *ui.Context) {
	y := a.ensureYT()
	if y.img != nil {
		defer y.img.sweep()
	}
	a.ytEnsureActiveLoaded()

	_, winH := c.Size()
	ui.Box(c.Key("yt-root")).Fill().Children(func() {
		a.mainVideo.background(c, pal.bg)
		if a.theater && a.ytPlaying() {
			ui.Row(c.Key("yt-theater-row")).Fill().AlignItems(ui.Stretch).Children(func() {
				a.ytPlayerView(c, y, y.top())
			})
			return
		}
		a.ytDock(c, y, winH)
		a.topRight(c)
		ui.Column(c.Key("yt-shell")).Fill().Children(func() {
			a.ytTopBar(c, y)
			ui.Column(c.Key("yt-main-body")).Grow(1).MinHeight(0).PaddingStart(contentLeft).Children(func() {
				if top := y.top(); top != nil {
					switch top.kind {
					case ytPageSearch:
						a.ytSearchView(c, y, top)
					case ytPagePlayer:
						a.ytPlayerView(c, y, top)
					case ytPageChannel:
						a.ytChannelView(c, y, top)
					}
					return
				}
				switch y.root {
				case ytRootExplore:
					a.ytExploreView(c, y)
				case ytRootSubs:
					a.ytSubsView(c, y)
				case ytRootLive:
					a.ytLiveView(c, y)
				case ytRootMine:
					a.ytMineView(c, y)
				default:
					a.ytHomeView(c, y)
				}
			})
		})
	})
}

func (a *app) ytDock(c *ui.Context, y *ytApp, winH float32) {
	type ytDockItem struct {
		key   string
		icon  *ui.SVG
		label string
		root  ytRootKind
	}
	items := []ytDockItem{
		{key: "home", icon: iconCompass, label: "首页", root: ytRootHome},
		{key: "explore", icon: iconSpark, label: "探索", root: ytRootExplore},
		{key: "subs", icon: iconFollow, label: "订阅", root: ytRootSubs},
		{key: "live", icon: iconLive, label: "直播", root: ytRootLive},
		{key: "mine", icon: iconUser, label: "我的", root: ytRootMine},
	}

	const dockItemH = float32(42)
	estH := float32(16) + float32(len(items))*(dockItemH+5) + dockItemH + 5 + 9 // 历史 and its divider
	dock := ui.Column(c.Key("yt-dock")).Absolute().Left(dockLeft).Top(max(66, (winH-estH)/2)).
		Padding(8, 7).Gap(5).Radius(22).Clip().AlignItems(ui.Stretch).
		Background(pal.dockTint).Border(1, pal.dockBorder).
		InsetShadow(0, 1, 0, 0, pal.dockInset).Shadow(0, 16, 38, -8, pal.dockShadow).ZIndex(35)
	progress := dock.AnimateTo("expand", onOff(dock.Hovered(), float32(1), 0), ui.Snappy)
	progress = min(max(progress, 0), 1)
	labelAlpha := min(max((progress-0.2)/0.8, 0), 1)
	dock.Width(dockCollapsedW + (dockExpandedW-dockCollapsedW)*progress)

	dock.Children(func() {
		if dockRow(c, "yt-dock:hist", iconHistory, "历史", a.hubUI.open, pal.accent, labelAlpha) {
			a.openHubHistory()
		}
		ui.Box(c.Key("yt-div-hist")).Height(1).Margin(2, 10).Background(pal.hairline)
		for _, it := range items {
			on := len(y.stack) == 0 && y.root == it.root
			btn := ui.ButtonBase(c.Key("yt-dock:" + it.key)).Row().Height(dockItemH).PaddingX(11).
				Gap(10).Radius(14).AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label(it.label)
			bg, color := ui.Transparent, pal.muted
			switch {
			case on:
				bg, color = pal.dockActiveBg, pal.accent
			case btn.Hovered():
				bg, color = pal.dockHoverBg, pal.text
			}
			btn.Background(btn.AnimateColor("bg", bg, ui.Animation{Duration: 140 * time.Millisecond, Oklab: true}))
			iconScale := float32(1)
			switch {
			case btn.Pressed():
				iconScale = 0.9
			case btn.Hovered():
				iconScale = 1.1
			}
			btn.Children(func() {
				ui.Icon(c, it.icon).Size(22, 22).TextColor(color).AnimatePose(ui.Pose{Scale: iconScale}, ui.Snappy)
				if labelAlpha > 0.01 {
					ui.Text(c, it.label).FontSize(13.5).FontWeight(onOff(on, 600, 500)).
						TextColor(color).SingleLine().Opacity(labelAlpha).
						AnimatePose(ui.Pose{X: (1 - labelAlpha) * -6}, ui.Snappy)
				}
			})
			if btn.Clicked() {
				if on {
					switch it.root {
					case ytRootHome:
						a.ytLoadHome(true)
					case ytRootExplore:
						a.ytLoadExplore(y.exploreIdx, true)
					case ytRootSubs:
						a.ytLoadSubs(true)
					case ytRootLive:
						a.ytLoadLive(true)
					case ytRootMine:
						a.ytLoadMine(y.mineTab, true)
					}
				} else {
					a.ytSelectRoot(it.root)
				}
			}
		}
	})
}

func (a *app) ytTopBar(c *ui.Context, y *ytApp) {
	ui.Row(c.Key("yt-topbar")).Height(topBarHeight).Padding(0, 8, 0, brandBarLeft()).Gap(4).AlignItems(ui.Center).DragWindow().Children(func() {
		a.topLeft(c, "yt-top-left", func() {
			if top := y.top(); top != nil {
				if iconButton(c.Key("yt-back"), iconBack, 18, pal.muted, "返回").Clicked() {
					a.ytPop()
				}
				ui.Text(c, top.title).FontSize(15).FontWeight(600).TextColor(pal.text).SingleLine().Shrink(1).MinWidth(0).MaxWidth(240)
			} else {
				a.brandSwitcher(c)
			}
		})

		left, fieldW := a.searchField(c)
		focused := c.Focused(y.searchBox)
		field := ui.Row(c.Key("yt-search-field")).Absolute().Top(10).Left(left).Width(fieldW).Height(36).
			Radius(10).Padding(0, 4, 0, 14).Gap(6).AlignItems(ui.Center).
			Background(onOff(focused, pal.searchFocus, pal.searchTint)).
			Border(1, onOff(focused, pal.focusBorder, pal.searchBorder)).
			Shadow(0, 6, 18, -8, pal.searchShadow)
		y.searchFieldEl = field
		field.Children(func() {
			in := ui.TextInputBase(c.Key("yt-search"), &a.query).Bind(&y.searchBox).Grow(1).MinWidth(0).
				Placeholder("搜索 YouTube 视频、频道或粘贴链接/ID").FontSize(13.5).Label("搜索 YouTube")
			if in.Submitted() {
				a.ytSearch(a.query)
			} else if in.Changed() {
				a.ytSuggest()
			}
			if a.query != "" {
				if iconButton(c.Key("yt-search-clear"), iconClose, 12, pal.muted, "清空搜索").Clicked() {
					a.query = ""
					y.sugs, y.sugFor = nil, ""
				}
			}
			ui.Box(c).Width(1).Height(16).Background(pal.hairline)
			goBtn := ui.ButtonBase(c.Key("yt-go")).Height(30).PaddingX(12).Gap(5).Radius(7).
				AlignItems(ui.Center).FocusRing(false).Label("搜索按钮")
			if goBtn.Hovered() {
				goBtn.Background(pal.hover)
			}
			goBtn.Children(func() {
				ui.Icon(c, iconSearch).Size(14, 14).TextColor(onOff(goBtn.Hovered(), pal.accent, pal.text))
				if fieldW >= searchIconW {
					ui.Text(c, "搜索").FontSize(13).FontWeight(600).TextColor(onOff(goBtn.Hovered(), pal.accent, pal.text)).SingleLine()
				}
			})
			if goBtn.Clicked() {
				a.ytSearch(a.query)
			}
		})
	})
}

func (a *app) ytSearchList(c *ui.Context) {
	y := a.yt
	if y == nil {
		return
	}
	q := strings.TrimSpace(a.query)
	hasRecent := a.hub != nil && len(a.hub.Searches(1)) > 0
	if q == "" && !hasRecent {
		return
	}
	var words []string
	if q != "" && q == y.sugFor {
		words = y.sugs[:min(10, len(y.sugs))]
	}
	if q != "" && len(words) == 0 && a.hub == nil {
		return
	}
	left, width := a.searchField(c)
	top := float32(topBarHeight - 4)
	if y.searchFieldEl.Valid() {
		if r := y.searchFieldEl.Bounds(); r.W > 100 {
			left, width, top = r.X, r.W, r.Y+r.H+4
		}
	}
	ui.Column(c.Key("yt-sug-list")).Absolute().Top(top).Left(left).Width(width).Padding(8, 6).Radius(10).
		Background(pal.popover).Border(1, pal.popoverBd).Shadow(0, 10, 30, -6, pal.cardShadow).ZIndex(60).Children(func() {
		a.hubSearchRows(c, q, func(w string) {
			a.query = w
			a.ytSearch(w)
		})
		for _, w := range words {
			row := ui.Row(c.Key("ytsug:" + w)).Height(34).PaddingX(10).Gap(10).Radius(6).AlignItems(ui.Center).Cursor(ui.CursorPointer).Label(w)
			row.HandleInput(func(ev ui.InputEvent) bool {
				if ev.Kind == ui.InputPointerDown && ev.Button == 0 {
					a.query = w
					a.ytSearch(w)
					return true
				}
				return false
			})
			if row.Hovered() {
				row.Background(pal.hover)
			}
			row.Children(func() {
				ui.Icon(c, iconSearch).Size(13, 13).TextColor(pal.faint)
				ui.Text(c, w).FontSize(13.5).TextColor(pal.text).SingleLine().Grow(1).Shrink(1).MinWidth(0)
			})
		}
	})
}

func (a *app) ytRefreshBtn(c *ui.Context, key string, loading bool, onClick func()) {
	rb := ui.ButtonBase(c.Key(key)).Height(30).PaddingX(12).Gap(5).Radius(6).
		AlignItems(ui.Center).FocusRing(false).Cursor(ui.CursorPointer).Label("刷新")
	rb.Background(onOff(rb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
	rb.Children(func() {
		refreshIcon(c, rb, 13, onOff(rb.Hovered(), pal.accent, pal.text))
		ui.Text(c, onOff(loading, "刷新中", "刷新")).FontSize(12.5).FontWeight(500).TextColor(onOff(rb.Hovered(), pal.accent, pal.text)).SingleLine()
	})
	if rb.Clicked() && onClick != nil {
		onClick()
	}
}

func (a *app) ytErrorBanner(c *ui.Context, key, msg string, onRetry func()) {
	if msg == "" {
		return
	}
	ui.Row(c.Key("yt-err:"+key)).Padding(14, 16).Gap(12).Radius(10).AlignItems(ui.Center).
		Background(pal.raised).Border(1, pal.accent.Alpha(0.32)).Children(func() {
		ui.Text(c, msg).FontSize(13).TextColor(pal.text).MaxLines(3).Grow(1).Shrink(1).MinWidth(0)
		if ui.Button(c.Key("yt-proxy-cfg:"+key), "代理设置").Clicked() {
			a.openSettings(settingsAccount)
		}
		if ui.Button(c.Key("yt-retry:"+key), "重试").Clicked() && onRetry != nil {
			onRetry()
		}
	})
}

func (a *app) ytNeedLoginCard(c *ui.Context, y *ytApp, title, desc string) {
	ui.Column(c.Key("yt-need-login")).Grow(1).Center().Padding(32).Children(func() {
		ui.Column(c).Width(420).Padding(24, 28).Gap(12).Radius(16).AlignItems(ui.Center).
			Background(pal.raised).Border(1, pal.cardBorder).Children(func() {
			if youtubeLogo != nil {
				ui.Image(c, youtubeLogo).Size(36, 36).Radius(8)
			}
			ui.Text(c, title).FontSize(16).FontWeight(700).TextColor(pal.strong)
			ui.Text(c, desc).FontSize(13).TextColor(pal.muted).TextAlign(ui.Center)
			ui.Row(c).Gap(10).Margin(6, 0, 0, 0).Children(func() {
				btn := ui.ButtonBase(c.Key("yt-need-login-btn")).Height(34).PaddingX(18).Radius(17).Center().FocusRing(false).Label("登录 YouTube")
				btn.Background(onOff(btn.Hovered(), pal.accent.Alpha(0.88), pal.accent)).Children(func() {
					ui.Text(c, "登录 YouTube").FontSize(13).FontWeight(600).TextColor(white)
				})
				if btn.Clicked() {
					a.ytOpenLogin()
				}
			})
		})
	})
}

func (a *app) ytHomeView(c *ui.Context, y *ytApp) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("yt-home-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		title := onOff(y.signedIn, "为你推荐", "精选发现")
		sub := onOff(y.signedIn, "基于你的 YouTube 账号推荐", "登录 YouTube 账号可同步个性化首页与订阅")
		ui.Text(c, title).FontSize(17).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, sub).FontSize(12.5).TextColor(pal.faint).Grow(1).SingleLine()
		if !y.signedIn {
			if a.ytActionPill(c, "yt-home-login", "登录同步推荐", false) {
				a.ytOpenLogin()
			}
		}
		a.ytRefreshBtn(c, "yt-home-refresh", y.home.loading && len(y.home.items) == 0, func() {
			a.ytLoadHome(true)
		})
	})

	a.ytVideoGrid(c, y, "home", y.home, "暂无推荐视频，请检查海外网络代理", func() {
		a.ytLoadHome(false)
	}, func() {
		a.ytLoadHome(len(y.home.items) == 0)
	})
}

func (a *app) ytExploreView(c *ui.Context, y *ytApp) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("yt-explore-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.ScrollHorizontal(c.Key("yt-explore-pills")).Grow(1).Height(38).Gap(8).AlignItems(ui.Center).Children(func() {
			for i, ch := range yt.ExploreChannels {
				if a.biliPill(c, fmt.Sprintf("ytexp:%d", i), ch.Name, y.exploreIdx == i) {
					y.exploreIdx = i
					l := y.exploreFeed(i)
					if !l.loaded && !l.loading {
						a.ytLoadExplore(i, true)
					}
				}
			}
		})
		l := y.exploreFeed(y.exploreIdx)
		a.ytRefreshBtn(c, "yt-explore-refresh", l.loading && len(l.items) == 0, func() {
			a.ytLoadExplore(y.exploreIdx, true)
		})
	})

	l := y.exploreFeed(y.exploreIdx)
	a.ytVideoGrid(c, y, fmt.Sprintf("explore:%d", y.exploreIdx), l, "该分区暂无视频", func() {
		a.ytLoadExplore(y.exploreIdx, false)
	}, func() {
		a.ytLoadExplore(y.exploreIdx, len(l.items) == 0)
	})
}

func (a *app) ytSubsView(c *ui.Context, y *ytApp) {
	if !y.signedIn {
		a.ytNeedLoginCard(c, y, "登录查看订阅更新", "一键授权或扫码登录 YouTube，即可同步你订阅的全部频道动态")
		return
	}
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("yt-subs-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "订阅更新").FontSize(17).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, "你订阅频道的最新投稿").FontSize(12.5).TextColor(pal.faint).Grow(1).SingleLine()
		a.ytRefreshBtn(c, "yt-subs-refresh", y.subs.loading && len(y.subs.items) == 0, func() {
			a.ytLoadSubs(true)
		})
	})
	a.ytVideoGrid(c, y, "subs", y.subs, "暂无订阅动态", func() {
		a.ytLoadSubs(false)
	}, func() {
		a.ytLoadSubs(len(y.subs.items) == 0)
	})
}

func (a *app) ytLiveView(c *ui.Context, y *ytApp) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("yt-live-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "YouTube 直播").FontSize(17).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, "全球正在进行的实时直播（原生 HLS 播放）").FontSize(12.5).TextColor(pal.faint).Grow(1).SingleLine()
		a.ytRefreshBtn(c, "yt-live-refresh", y.live.loading && len(y.live.items) == 0, func() {
			a.ytLoadLive(true)
		})
	})
	a.ytVideoGrid(c, y, "live", y.live, "暂无正在直播的频道", func() {
		a.ytLoadLive(false)
	}, func() {
		a.ytLoadLive(len(y.live.items) == 0)
	})
}

func (a *app) ytMineView(c *ui.Context, y *ytApp) {
	if !y.signedIn {
		a.ytNeedLoginCard(c, y, "登录同步个人片库", "查看你在 YouTube 的观看历史、稍后观看列表以及赞过的视频")
		return
	}
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	tabs := []string{"观看历史", "稍后观看", "赞过的视频"}
	ui.Column(c.Key("yt-mine-head-wrap")).FillWidth().Children(func() {
		ui.Row(c.Key("yt-mine-head")).Height(44).Padding(0, inset+barGutter, 0, inset).Gap(22).AlignItems(ui.Center).Children(func() {
			for i, lbl := range tabs {
				if a.biliUnderlineTab(c, fmt.Sprintf("ytmine:%d", i), lbl, y.mineTab == i) && y.mineTab != i {
					y.mineTab = i
					l := y.mineFeed(i)
					if !l.loaded && !l.loading {
						a.ytLoadMine(i, true)
					}
				}
			}
			ui.Spacer(c)
			l := y.mineFeed(y.mineTab)
			a.ytRefreshBtn(c, "yt-mine-refresh", l.loading && len(l.items) == 0, func() {
				a.ytLoadMine(y.mineTab, true)
			})
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
	})

	l := y.mineFeed(y.mineTab)
	a.ytVideoGrid(c, y, fmt.Sprintf("mine:%d", y.mineTab), l, "这里还没有视频", func() {
		a.ytLoadMine(y.mineTab, false)
	}, func() {
		a.ytLoadMine(y.mineTab, len(l.items) == 0)
	})
}

func (a *app) ytSearchView(c *ui.Context, y *ytApp, p *ytPage) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("yt-search-head")).Height(44).Padding(0, inset+barGutter, 0, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, fmt.Sprintf("「%s」的搜索结果", p.query)).FontSize(15).FontWeight(600).TextColor(pal.strong).Grow(1).SingleLine()
		a.ytRefreshBtn(c, "yt-search-refresh", p.results.loading && len(p.results.items) == 0, func() {
			a.ytSearch(p.query)
		})
	})
	a.ytVideoGrid(c, y, "search:"+p.query, p.results, "没有找到相关 YouTube 视频", func() {
		if y.svc != nil {
			svc := y.svc
			q := p.query
			a.ytLoadFeed(p.results, false, func(ctx context.Context, cont string) (yt.FeedPage, error) {
				return svc.Search(ctx, q, cont)
			})
		}
	}, func() {
		a.ytSearch(p.query)
	})
}

func (a *app) ytChannelView(c *ui.Context, y *ytApp, p *ytPage) {
	st := p.channel
	if st == nil {
		return
	}
	winW, _ := c.Size()
	inset := biliPageInset(winW)

	ui.Column(c.Key("yt-ch-head")).Padding(8, inset+barGutter, 10, inset).Gap(12).Children(func() {
		if st.info.Banner != "" && y.img != nil {
			if bmp := y.img.getSized(st.info.Banner, 1200); bmp != nil {
				ui.Box(c).FillWidth().Height(110).Radius(12).Clip().Background(pal.well).Children(func() {
					ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
				})
			}
		}
		ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
			a.ytAvatar(c, y, st.info.Avatar, st.info.Name, 58)
			ui.Column(c).Gap(3).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				ui.Text(c, ytFirstNonEmpty(st.info.Name, st.info.ID)).FontSize(18).FontWeight(700).TextColor(pal.strong).SingleLine()
				meta := []string{}
				if st.info.Handle != "" {
					meta = append(meta, st.info.Handle)
				}
				if st.info.SubCountText != "" {
					meta = append(meta, st.info.SubCountText)
				}
				if len(meta) > 0 {
					ui.Text(c, strings.Join(meta, " · ")).FontSize(12.5).TextColor(pal.muted).SingleLine()
				}
				if st.info.Description != "" {
					ui.Text(c, st.info.Description).FontSize(12).TextColor(pal.faint).MaxLines(2)
				}
			})
			subLbl := onOff(st.info.Subscribed, "已订阅", "订阅")
			subBtn := ui.ButtonBase(c.Key("yt-ch-sub")).Height(34).PaddingX(16).Radius(17).Center().FocusRing(false).Label(subLbl)
			if st.info.Subscribed {
				subBtn.Background(pal.pillBg).Border(1, pal.pillBorder)
			} else {
				subBtn.Background(onOff(subBtn.Hovered(), pal.accent.Alpha(0.88), pal.accent))
			}
			subBtn.Children(func() {
				ui.Text(c, subLbl).FontSize(13).FontWeight(600).TextColor(onOff(st.info.Subscribed, pal.text, white))
			})
			if subBtn.Clicked() {
				a.ytToggleChannelSubscribe(st)
			}
			a.ytRefreshBtn(c, "yt-ch-refresh", st.loading, func() {
				a.ytLoadChannel(st, true)
			})
		})
	})
	ui.Box(c).FillWidth().Height(1).Background(pal.hairline)

	a.ytVideoGrid(c, y, "ch:"+st.info.ID, st.videos, "该频道暂无公开视频", func() {
		a.ytLoadChannel(st, false)
	}, func() {
		a.ytLoadChannel(st, len(st.videos.items) == 0)
	})
}

func (a *app) ytVideoGrid(c *ui.Context, y *ytApp, key string, l *ytVideoList, emptyText string, onMore, onRetry func()) {
	if l == nil {
		return
	}
	w, _ := c.Size()
	inset := biliPageInset(w)
	inner := max(480, w-contentLeft-inset*2-barGutter)
	cols := max(3, min(5, int((inner+20)/(260+20))))
	nCardRows := 0
	if len(l.items) > 0 {
		nCardRows = (len(l.items) + cols - 1) / cols
	}
	totalRows := nCardRows + 1
	l.list.KeepOffset = true
	l.list.Key = func(row int) any {
		if row == nCardRows {
			return "yt-foot"
		}
		return row
	}

	ui.List(c.Key("yt-grid:"+key), &l.list, totalRows, func(row int) {
		if row >= nCardRows-2 && l.hasMore && !l.loading && l.err == "" && onMore != nil {
			onMore()
		}
		if row == nCardRows {
			ui.Column(c.Key("yt-grid-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				if l.err != "" {
					a.ytErrorBanner(c, key, l.err, onRetry)
					return
				}
				text := ""
				switch {
				case l.loading:
					text = "载入中…"
				case l.loaded && len(l.items) == 0:
					text = emptyText
				case l.loaded && !l.hasMore:
					text = "没有更多了"
				}
				if text != "" {
					ui.Text(c, text).FontSize(12.5).TextColor(pal.faint)
				}
			})
			return
		}
		start := row * cols
		ui.Row(c).Padding(0, inset+barGutter, 22, inset).Gap(20).AlignItems(ui.Start).Children(func() {
			for j := range cols {
				idx := start + j
				if idx < len(l.items) {
					a.ytVideoCard(c.Key(fmt.Sprintf("%d:%s", idx, l.items[idx].ID)), y, l.items[idx]).Grow(1).Basis(0).MinWidth(0)
				} else {
					ui.Box(c).Grow(1).Basis(0).MinWidth(0)
				}
			}
		})
	}).Grow(1).Padding(6, 0, 0, 0)
}

func (a *app) ytVideoCard(c *ui.Context, y *ytApp, v yt.Video) ui.Element {
	wrap := ui.Column(c).AlignItems(ui.Stretch).Gap(8)
	wrap.Children(func() {
		mainBtn := ui.ButtonBase(c.Key("open")).Column().AlignItems(ui.Stretch).Justify(ui.Start).Gap(8).FocusRing(false).Label(v.Title)
		mainBtn.Children(func() {
			// A Short's cover is its 9:16 frame: shown whole on black, not cropped to a sliver.
			coverBg, coverFit := pal.well, ui.Cover
			if v.IsShort {
				coverBg, coverFit = ui.RGB(0, 0, 0), ui.Contain
			}
			cover := ui.Box(c).AspectRatio(16.0 / 9.0).Radius(8).Clip().Background(coverBg)
			cover.Children(func() {
				if y.img != nil && v.Cover != "" {
					if bmp := y.img.getSized(v.Cover, coverEdge); bmp != nil {
						ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(coverFit).Transition(coverFade)
					}
				}
				if mainBtn.Hovered() {
					ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGBA(255, 255, 255, 0.06))
				}
				if v.IsLive {
					ui.Box(c).Absolute().Right(6).Bottom(6).Padding(2, 6).Radius(4).Background(youtubeAccent).Children(func() {
						ui.Text(c, "LIVE").FontSize(10.5).FontWeight(700).TextColor(white).SingleLine()
					})
				} else if v.IsShort {
					ui.Box(c).Absolute().Right(6).Bottom(6).Padding(2, 6).Radius(4).Background(youtubeAccent).Children(func() {
						ui.Text(c, "Shorts").FontSize(10.5).FontWeight(700).TextColor(white).SingleLine()
					})
				} else if v.DurationText != "" {
					ui.Box(c).Absolute().Right(6).Bottom(6).Padding(2, 6).Radius(4).Background(ui.RGBA(0, 0, 0, 0.78)).Children(func() {
						ui.Text(c, v.DurationText).FontSize(11).FontWeight(600).TextColor(white).SingleLine()
					})
				}
			})

			titleColor := pal.text
			if mainBtn.Hovered() {
				titleColor = pal.accent
			}
			ui.Box(c).MinHeight(38).Children(func() {
				ui.Text(c, v.Title).FontSize(14).FontWeight(500).TextColor(titleColor).MaxLines(2)
			})
		})
		if mainBtn.Hovered() {
			a.ytNoteCardHover(c, v)
		}
		if mainBtn.Clicked() {
			a.ytOpenVideo(v)
		}

		// Channel + views/publish metadata row.
		chRow := ui.ButtonBase(c.Key("ch")).Row().Gap(8).AlignItems(ui.Start).Justify(ui.Start).FocusRing(false).Label(ytFirstNonEmpty(v.Author, "频道"))
		chColor := pal.muted
		if chRow.Hovered() && v.ChannelID != "" {
			chColor = pal.accent
		}
		chRow.Children(func() {
			if v.AuthorAvatar != "" || v.Author != "" {
				a.ytAvatar(c, y, v.AuthorAvatar, v.Author, 26)
			}
			ui.Column(c).Gap(2).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				if v.Author != "" {
					ui.Text(c, v.Author).FontSize(12).FontWeight(500).TextColor(chColor).SingleLine()
				}
				metaParts := []string{}
				if v.ViewText != "" {
					metaParts = append(metaParts, v.ViewText)
				}
				if v.PublishText != "" {
					metaParts = append(metaParts, v.PublishText)
				}
				if len(metaParts) > 0 {
					ui.Text(c, strings.Join(metaParts, " · ")).FontSize(11.5).TextColor(pal.faint).SingleLine()
				}
			})
		})
		if chRow.Clicked() && v.ChannelID != "" {
			a.ytOpenChannel(v.ChannelID, v.Author, v.AuthorAvatar)
		}
	})
	return wrap
}

func (a *app) ytAvatar(c *ui.Context, y *ytApp, url, name string, size float32) {
	ui.Box(c).Size(size, size).Radius(size / 2).Clip().Background(pal.well).Center().Shrink(0).Children(func() {
		if y != nil && y.img != nil && url != "" {
			if bmp := y.img.getSized(url, avatarEdge); bmp != nil {
				ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
				return
			}
		}
		ch := "Y"
		if r := []rune(strings.TrimLeft(strings.TrimSpace(name), "@")); len(r) > 0 { // a handle's first letter, not its @
			ch = strings.ToUpper(string(r[0]))
		}
		ui.Text(c, ch).FontSize(size * 0.42).FontWeight(600).TextColor(pal.muted)
	})
}
