package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/bili"
)

const (
	biliMaxContentW = 1500
	biliCardMinW    = 280 // a home grid card's least width
	biliCardGap     = 24
)

// biliPageInset returns balanced left/right margins inside the right-of-dock
// content canvas, capping feed width cleanly on ultra-wide monitors.
func biliPageInset(winW float32) float32 {
	avail := winW - contentLeft
	if avail > biliMaxContentW+40 {
		return (avail - biliMaxContentW) / 2
	}
	return 16
}

// biliView renders MyBili with the app's floating glass left Dock + clean top
// bar, paired with authentic bilibili.com Web content layouts inside the main
// canvas (2-row channel grid homepage, classic two-column watch page, and
// live.bilibili.com live room).
func (a *app) biliView(c *ui.Context) {
	b := a.ensureBili()
	if b.img != nil {
		defer b.img.sweep()
	}
	a.biliEnsureActiveLoaded()

	_, winH := c.Size()
	ui.Box(c.Key("bili-root")).Fill().Children(func() {
		a.mainVideo.background(c, pal.bg)
		if a.theater && (a.biliPlaying() || a.biliLivePlaying()) {
			ui.Row(c.Key("bili-theater-row")).Fill().AlignItems(ui.Stretch).Children(func() {
				if a.biliLivePlaying() {
					a.biliLivePlayerView(c, b, b.top())
				} else {
					a.biliPlayerView(c, b, b.top())
				}
			})
			return
		}
		a.biliDock(c, b, winH)
		a.topRight(c)
		ui.Column(c.Key("bili-shell")).Fill().Children(func() {
			a.biliTopBar(c, b)
			ui.Column(c.Key("bili-main-body")).Grow(1).MinHeight(0).PaddingStart(contentLeft).Children(func() {
				if top := b.top(); top != nil {
					switch top.kind {
					case biliPageSearch:
						a.biliSearchView(c, b, top)
					case biliPagePlayer:
						a.biliPlayerView(c, b, top)
					case biliPageSpace:
						a.biliSpaceView(c, b, top)
					case biliPageLive:
						a.biliLivePlayerView(c, b, top)
					}
					return
				}
				switch b.root {
				case biliRootDynamic:
					a.biliDynamicView(c, b)
				case biliRootPopular:
					a.biliPopularView(c, b)
				case biliRootRank:
					a.biliRankView(c, b)
				case biliRootPGC:
					a.biliPGCView(c, b)
				case biliRootLive:
					a.biliLiveLobbyView(c, b)
				case biliRootMine:
					a.biliMineView(c, b)
				default:
					a.biliHomeView(c, b)
				}
			})
		})
	})
}

// biliDock mirrors MyDouyin / MyHongguo's floating glass left dock for MyBili's
// primary roots (首页 / 动态 / 热门 / 排行榜 / 番剧 / 直播 / 我的).
func (a *app) biliDock(c *ui.Context, b *biliApp, winH float32) {
	type biliDockItem struct {
		key   string
		icon  *ui.SVG
		label string
		root  biliRootKind
	}
	items := []biliDockItem{
		{key: "home", icon: iconCompass, label: "首页", root: biliRootHome},
		{key: "dynamic", icon: iconFollow, label: "动态", root: biliRootDynamic},
		{key: "popular", icon: iconSpark, label: "热门", root: biliRootPopular},
		{key: "rank", icon: iconTrend, label: "排行榜", root: biliRootRank},
		{key: "pgc", icon: iconDrama, label: "番剧", root: biliRootPGC},
		{key: "live", icon: iconLive, label: "直播", root: biliRootLive},
		{key: "mine", icon: iconUser, label: "我的", root: biliRootMine},
	}

	const dockItemH = float32(42)
	estH := float32(16) + float32(len(items))*(dockItemH+5) + dockItemH + 5 + 9 // 历史 and its divider
	dock := ui.Column(c.Key("bili-dock")).Absolute().Left(dockLeft).Top(max(66, (winH-estH)/2)).
		Padding(8, 7).Gap(5).Radius(22).Clip().AlignItems(ui.Stretch).
		Background(pal.dockTint).Border(1, pal.dockBorder).
		InsetShadow(0, 1, 0, 0, pal.dockInset).Shadow(0, 16, 38, -8, pal.dockShadow).ZIndex(35)
	progress := dock.AnimateTo("expand", onOff(dock.Hovered(), float32(1), 0), ui.Snappy)
	progress = min(max(progress, 0), 1)
	labelAlpha := min(max((progress-0.2)/0.8, 0), 1)
	dock.Width(dockCollapsedW + (dockExpandedW-dockCollapsedW)*progress)

	dock.Children(func() {
		if dockRow(c, "bili-dock:hist", iconHistory, "历史", a.hubUI.open, pal.accent, labelAlpha) {
			a.openHubHistory()
		}
		ui.Box(c.Key("bili-div-hist")).Height(1).Margin(2, 10).Background(pal.hairline)
		for _, it := range items {
			on := len(b.stack) == 0 && b.root == it.root
			btn := ui.ButtonBase(c.Key("bili-dock:" + it.key)).Row().Height(dockItemH).PaddingX(11).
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
				a.biliSelectRoot(it.root)
			}
		}
	})
}

// biliTopBar matches MyDouyin / MyHongguo's clean top bar geometry: brand
// switcher or back+title on the left, centered Bilibili search bar in the
// middle, DragWindow on empty space, and shared topRight controls on the right.
func (a *app) biliTopBar(c *ui.Context, b *biliApp) {
	ui.Row(c.Key("bili-topbar")).Height(topBarHeight).Padding(0, 8, 0, brandBarLeft()).Gap(4).AlignItems(ui.Center).DragWindow().Children(func() {
		a.topLeft(c, "bili-top-left", func() {
			if top := b.top(); top != nil {
				if iconButton(c.Key("bili-back"), iconBack, 18, pal.muted, "返回").Clicked() {
					a.biliPop()
				}
				if top.kind != biliPagePlayer { // the watch page heads itself with the title
					ui.Text(c, top.title).FontSize(15).FontWeight(600).TextColor(pal.text).SingleLine().Shrink(1).MinWidth(0).MaxWidth(240)
				}
			} else {
				a.brandSwitcher(c)
			}
		})

		left, fieldW := a.searchField(c)
		focused := c.Focused(b.searchBox)
		field := ui.Row(c.Key("bili-search-field")).Absolute().Top(10).Left(left).Width(fieldW).Height(36).
			Radius(10).Padding(0, 4, 0, 14).Gap(6).AlignItems(ui.Center).
			Background(onOff(focused, pal.searchFocus, pal.searchTint)).
			Border(1, onOff(focused, pal.focusBorder, pal.searchBorder)).
			Shadow(0, 6, 18, -8, pal.searchShadow)
		b.searchFieldEl = field
		field.Children(func() {
			in := ui.TextInputBase(c.Key("bili-search"), &a.query).Bind(&b.searchBox).Grow(1).MinWidth(0).
				Placeholder("搜索视频、番剧、UP主或粘贴 BV 号").FontSize(13.5).Label("搜索")
			if in.Submitted() {
				a.biliSearch(a.query)
			} else if in.Changed() {
				a.biliSuggest()
			}
			if a.query != "" {
				if iconButton(c.Key("bili-search-clear"), iconClose, 12, pal.muted, "清空搜索").Clicked() {
					a.query = ""
					b.sugs, b.sugFor = nil, ""
				}
			}
			ui.Box(c).Width(1).Height(16).Background(pal.hairline)
			goBtn := ui.ButtonBase(c.Key("bili-go")).Height(30).PaddingX(12).Gap(5).Radius(7).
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
				a.biliSearch(a.query)
			}
		})
	})
}

func (a *app) biliSearchList(c *ui.Context) {
	b := a.bili
	if b == nil {
		return
	}
	q := strings.TrimSpace(a.query)
	left, width := a.searchField(c)
	top := float32(topBarHeight - 4)
	if b.searchFieldEl.Valid() {
		if r := b.searchFieldEl.Bounds(); r.W > 100 {
			left, width, top = r.X, r.W, r.Y+r.H+4
		}
	}

	if q != "" {
		var words []string
		if q == b.sugFor {
			words = b.sugs[:min(10, len(b.sugs))]
		}
		if len(words) == 0 && a.hub == nil {
			return
		}
		ui.Column(c.Key("bili-sug-list")).Absolute().Top(top).Left(left).Width(width).Padding(8, 6).Radius(10).
			Background(pal.popover).Border(1, pal.popoverBd).Shadow(0, 10, 30, -6, pal.cardShadow).ZIndex(60).Children(func() {
			a.hubSearchRows(c, q, func(w string) {
				a.query = w
				a.biliSearch(w)
			})
			for _, w := range words {
				row := ui.Row(c.Key("bsug:" + w)).Height(34).PaddingX(10).Gap(10).Radius(6).AlignItems(ui.Center).Cursor(ui.CursorPointer).Label(w)
				row.HandleInput(func(ev ui.InputEvent) bool {
					if ev.Kind == ui.InputPointerDown && ev.Button == 0 {
						a.query = w
						a.biliSearch(w)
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
		return
	}

	hasRecent := a.hub != nil && len(a.hub.Searches(1)) > 0
	if len(b.hot) == 0 && !hasRecent {
		return
	}
	ui.Column(c.Key("bili-hot-list")).Absolute().Top(top).Left(left).Width(width).Padding(10, 8).Gap(4).Radius(10).
		Background(pal.popover).Border(1, pal.popoverBd).Shadow(0, 10, 30, -6, pal.cardShadow).ZIndex(60).Children(func() {
		a.hubSearchRows(c, "", func(w string) {
			a.query = w
			a.biliSearch(w)
		})
		if len(b.hot) > 0 {
			ui.Text(c, "bilibili 热搜").FontSize(12).FontWeight(600).TextColor(pal.faint).Margin(0, 8, 4, 8)
		}
		for i, hw := range b.hot[:min(10, len(b.hot))] {
			row := ui.Row(c.Key(fmt.Sprintf("bhot:%d:%s", i, hw.Keyword))).Height(32).PaddingX(8).Gap(10).Radius(6).
				AlignItems(ui.Center).Cursor(ui.CursorPointer).Label(hw.ShowName)
			if row.Hovered() {
				row.Background(pal.hover)
			}
			row.HandleInput(func(ev ui.InputEvent) bool {
				if ev.Kind == ui.InputPointerDown && ev.Button == 0 {
					a.query = hw.Keyword
					a.biliSearch(hw.Keyword)
					return true
				}
				return false
			})
			row.Children(func() {
				color := pal.faint
				switch i {
				case 0:
					color = pal.accent
				case 1, 2:
					color = ui.Hex("#ff9f43")
				}
				ui.Text(c, fmt.Sprint(i+1)).FontSize(12.5).FontWeight(700).TextColor(color).Width(18)
				ui.Text(c, hw.ShowName).FontSize(13).TextColor(pal.text).SingleLine().Grow(1).Shrink(1).MinWidth(0)
			})
		}
	})
}

func (a *app) biliPill(c *ui.Context, key, label string, active bool) bool {
	btn := ui.ButtonBase(c.Key(key)).Height(30).PaddingX(12).Radius(6).Center().FocusRing(false).Label(label)
	bg, tc := pal.pillBg, pal.muted
	switch {
	case active:
		bg, tc = pal.accent.Alpha(0.14), pal.accent
		btn.Border(1, pal.accent.Alpha(0.38))
	case btn.Hovered():
		bg, tc = pal.pillHoverBg, pal.text
	}
	btn.Background(bg).Children(func() {
		ui.Text(c, label).FontSize(12.5).FontWeight(onOff(active, 600, 500)).TextColor(tc).SingleLine()
	})
	return btn.Clicked()
}

// biliUnderlineTab renders a classic bilibili.com underline tab button.
func (a *app) biliUnderlineTab(c *ui.Context, key, label string, active bool) bool {
	btn := ui.ButtonBase(c.Key(key)).Column().Height(38).PaddingX(4).Justify(ui.Center).AlignItems(ui.Center).
		Gap(5).FocusRing(false).Label(label)
	tc := pal.muted
	if active {
		tc = pal.accent
	} else if btn.Hovered() {
		tc = pal.text
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(14).FontWeight(onOff(active, 600, 500)).TextColor(tc).SingleLine()
		bar := ui.Box(c).Width(20).Height(2.5).Radius(2)
		if active {
			bar.Background(pal.accent)
		}
	})
	return btn.Clicked()
}

func (a *app) biliErrorBanner(c *ui.Context, key, msg string, onRetry func()) {
	if msg == "" {
		return
	}
	ui.Row(c.Key("bili-err:"+key)).Padding(14, 16).Gap(12).Radius(10).AlignItems(ui.Center).
		Background(pal.raised).Border(1, pal.accent.Alpha(0.32)).Children(func() {
		ui.Text(c, msg).FontSize(13).TextColor(pal.text).MaxLines(2).Grow(1).Shrink(1).MinWidth(0)
		if ui.Button(c.Key("bili-retry:"+key), "重试").Clicked() && onRetry != nil {
			onRetry()
		}
	})
}

// biliHomeView renders the authentic bilibili.com Web homepage channel grid
// (2-row compact partition tiles + stacked 换一换) above the 16:9 card feed,
// paired with the floating left Dock for root navigation.
func (a *app) biliHomeView(c *ui.Context, b *biliApp) {
	l := b.homeList(b.partitionID)
	winW, _ := c.Size()
	inset := biliPageInset(winW)

	// Authentic bilibili.com 2-row Channel Tile Grid + stacked 换一换
	ui.Row(c.Key("bili-channel-bar")).Padding(8, inset+barGutter, 10, inset).Gap(14).AlignItems(ui.Center).Children(func() {
		perRow := 12
		if winW > 0 && winW < 1080 {
			perRow = 8
		} else if winW > 0 && winW < 1220 {
			perRow = 10
		}
		parts := bili.HomePartitions
		needToggle := len(parts) > perRow*2
		var rows [][]bili.Partition
		if !needToggle || b.channelsExpanded {
			for i := 0; i < len(parts); i += perRow {
				rows = append(rows, parts[i:min(i+perRow, len(parts))])
			}
		} else {
			rows = append(rows, parts[:min(perRow, len(parts))])
			if len(parts) > perRow {
				// Reserve the last slot of row 2 for the "更多 ▾" expand tile.
				rows = append(rows, parts[perRow:min(perRow*2-1, len(parts))])
			}
		}
		renderTile := func(pt bili.Partition) {
			active := b.partitionID == pt.ID
			btn := ui.ButtonBase(c.Key(fmt.Sprintf("bpt:%d", pt.ID))).Height(28).Radius(6).
				Grow(1).Basis(0).MinWidth(0).Center().FocusRing(false).Label(pt.Name)
			switch {
			case active:
				btn.Background(pal.accent.Alpha(0.14)).Border(1, pal.accent.Alpha(0.4))
			case btn.Hovered():
				btn.Background(pal.pillHoverBg)
			default:
				btn.Background(pal.pillBg)
			}
			btn.Children(func() {
				ui.Text(c, pt.Name).FontSize(12.5).FontWeight(onOff(active, 600, 400)).
					TextColor(onOff(active, pal.accent, pal.text)).SingleLine()
			})
			if btn.Clicked() {
				a.biliSelectPartition(pt.ID)
			}
		}
		renderMoreTile := func(expanded bool) {
			lbl := onOff(expanded, "收起 ▴", "更多 ▾")
			btn := ui.ButtonBase(c.Key("bpt:more")).Height(28).Radius(6).
				Grow(1).Basis(0).MinWidth(0).Center().FocusRing(false).Label(lbl)
			btn.Background(onOff(btn.Hovered(), pal.pillHoverBg, pal.pillBg)).Children(func() {
				ui.Text(c, lbl).FontSize(12).FontWeight(500).TextColor(pal.muted).SingleLine()
			})
			if btn.Clicked() {
				b.channelsExpanded = !b.channelsExpanded
			}
		}
		ui.Column(c.Key("bili-channel-grid")).Grow(1).MinWidth(0).Gap(8).Children(func() {
			for ri, r := range rows {
				ui.Row(c.Key(fmt.Sprintf("bch-row:%d", ri))).FillWidth().Gap(8).Children(func() {
					for _, pt := range r {
						renderTile(pt)
					}
					used := len(r)
					if needToggle && ri == len(rows)-1 {
						renderMoreTile(b.channelsExpanded)
						used++
					}
					for i := used; i < perRow; i++ {
						ui.Box(c).Grow(1).Basis(0).MinWidth(0)
					}
				})
			}
		})

		ui.Box(c).Width(1).Height(48).Background(pal.hairline)

		// Right: Bilibili's signature stacked 换一换 button
		refreshLabel := onOff(l.loading && len(l.items) == 0, "刷新中", "换一换")
		rb := ui.ButtonBase(c.Key("bili-home-refresh")).Column().Width(56).Height(64).Gap(5).Radius(8).
			Center().FocusRing(false).Cursor(ui.CursorPointer).Label("换一换").Shrink(0)
		rb.Background(onOff(rb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
		rb.Children(func() {
			refreshIcon(c, rb, 16, onOff(rb.Hovered(), pal.accent, pal.text))
			ui.Text(c, refreshLabel).FontSize(11.5).FontWeight(500).TextColor(onOff(rb.Hovered(), pal.accent, pal.text)).SingleLine()
		})
		if rb.Clicked() {
			a.biliRefreshHome(b.partitionID)
		}
	})

	a.biliVideoGrid(c, b, fmt.Sprintf("home:%d", b.partitionID), l, "暂无推荐视频", func() {
		a.biliLoadHome(b.partitionID, false)
	}, func() {
		a.biliLoadHome(b.partitionID, len(l.items) == 0)
	})
}

func (a *app) biliPopularView(c *ui.Context, b *biliApp) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Row(c.Key("bili-popular-bar")).Height(48).Padding(4, inset+barGutter, 4, inset).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "综合热门").FontSize(17).FontWeight(700).TextColor(pal.strong)
		ui.Text(c, "当前全站热度飙升视频").FontSize(12.5).TextColor(pal.faint).Grow(1).SingleLine()
		rb := ui.ButtonBase(c.Key("bili-popular-refresh")).Height(30).PaddingX(12).Gap(5).Radius(6).
			AlignItems(ui.Center).FocusRing(false).Cursor(ui.CursorPointer).Label("刷新热门")
		rb.Background(onOff(rb.Hovered(), pal.pillHoverBg, pal.pillBg)).Border(1, pal.pillBorder)
		rb.Children(func() {
			refreshIcon(c, rb, 13, pal.text)
			ui.Text(c, "刷新").FontSize(12.5).FontWeight(500).TextColor(pal.text).SingleLine()
		})
		if rb.Clicked() {
			a.biliLoadPopular(true)
		}
	})

	l := b.popular
	a.biliVideoGrid(c, b, "popular", l, "暂无热门视频", func() {
		a.biliLoadPopular(false)
	}, func() {
		a.biliLoadPopular(len(l.items) == 0)
	})
}

func (a *app) biliRankView(c *ui.Context, b *biliApp) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.ScrollHorizontal(c.Key("bili-rank-cats")).Height(42+barGutter).Padding(6, inset+barGutter, barGutter, inset).Gap(8).AlignItems(ui.Center).Children(func() {
		for _, rc := range bili.RankCategories {
			if a.biliPill(c, fmt.Sprintf("brk:%d", rc.ID), rc.Name, b.rankRID == rc.ID) {
				a.biliSelectRank(rc.ID)
			}
		}
	})

	l := b.rankList(b.rankRID)
	nItems := len(l.items)
	cols := biliWideCols(winW, inset)
	nRows := (nItems + cols - 1) / cols
	l.list.KeepOffset = true
	l.list.Key = func(row int) any {
		if row == nRows {
			return "rank-foot"
		}
		return fmt.Sprintf("%d:%s", cols, l.items[row*cols].BVID)
	}
	ui.List(c.Key(fmt.Sprintf("bili-rank-list:%d", b.rankRID)), &l.list, nRows+1, func(row int) {
		if row == nRows {
			ui.Column(c.Key("bili-rank-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				if l.err != "" {
					a.biliErrorBanner(c, fmt.Sprintf("rank:%d", b.rankRID), l.err, func() {
						a.biliLoadRank(b.rankRID)
					})
					return
				}
				text := ""
				switch {
				case l.loading:
					text = "载入榜单中…"
				case l.loaded && nItems == 0:
					text = "暂无排行榜数据"
				case l.loaded:
					text = fmt.Sprintf("已展示前 %d 名", nItems)
				}
				if text != "" {
					ui.Text(c, text).FontSize(12.5).TextColor(pal.faint)
				}
			})
			return
		}
		biliWideRow(c, inset, cols, row, nItems, func(i int) { a.biliRankCard(c, b, i, l.items[i]) })
	}).Grow(1).Padding(4, 0, 0, 0)
}

// biliWideCardMinW is the least width of a card in the two-across lists:
// 排行榜, 观看历史 and 稍后再看.
const biliWideCardMinW = 480

// biliWideCols is how many cards across those lists take: two where the
// window has room for two.
func biliWideCols(winW, inset float32) int {
	if winW-contentLeft-inset*2-barGutter >= 2*biliWideCardMinW+biliCardGap {
		return 2
	}
	return 1
}

// biliWideRow lays out row of those lists, cols cards of n across, card
// drawing the i-th; a short last row keeps its cards their width.
func biliWideRow(c *ui.Context, inset float32, cols, row, n int, card func(i int)) {
	ui.Row(c).Padding(0, inset+barGutter, 20, inset).Gap(biliCardGap).AlignItems(ui.Stretch).Children(func() {
		for j := range cols {
			if i := row*cols + j; i < n {
				card(i)
			} else {
				ui.Box(c).Grow(1).Basis(0).MinWidth(0)
			}
		}
	})
}

// biliWideCard is a video in those lists: its cover with the length on it
// and what the list marks over it, the title, the list's lines under it, and
// beside them what else the list offers for it, as 稍后再看's remove button.
type biliWideCard struct {
	key, title, cover string
	dur               time.Duration
	mark              func() // over the cover
	foot              func() // under the title, at the cover's foot
	aside             func() // after the text
}

// biliWideCardView draws wc and reports whether it was clicked to open.
func (a *app) biliWideCardView(c *ui.Context, b *biliApp, wc biliWideCard) bool {
	const thumbW, thumbH = 248, 140
	card := ui.Row(c.Key(wc.key)).Grow(1).Basis(0).MinWidth(0).Padding(14).Gap(12).Radius(14).AlignItems(ui.Stretch)
	card.Background(onOff(card.Hovered(), pal.hover, pal.raised))
	open := false
	card.Children(func() {
		btn := ui.ButtonBase(c.Key("open")).Row().Grow(1).Shrink(1).MinWidth(0).Gap(18).
			AlignItems(ui.Stretch).Justify(ui.Start).FocusRing(false).Label(wc.title)
		btn.Children(func() {
			ui.Box(c).Size(thumbW, thumbH).Shrink(0).Radius(10).Clip().Background(pal.press).Children(func() {
				if bmp := b.img.getSized(bili.ResizeImageURL(wc.cover, 480, 270), thumbEdge); bmp != nil {
					ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover).Transition(coverFade)
				}
				if wc.dur > 0 {
					ui.Box(c).Absolute().Right(7).Bottom(7).Padding(2, 6).Radius(5).Background(ui.RGBA(0, 0, 0, 0.72)).Children(func() {
						ui.Text(c, biliClock(wc.dur)).FontSize(12).FontWeight(600).TextColor(white).SingleLine()
					})
				}
				if wc.mark != nil {
					wc.mark()
				}
			})
			ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Padding(4, 0).Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, wc.title).FontSize(16).FontWeight(500).LineHeight(1.5).
					TextColor(onOff(card.Hovered(), pal.accent, pal.strong)).MaxLines(2)
				ui.Column(c).Gap(9).Children(wc.foot)
			})
		})
		open = btn.Clicked()
		if wc.aside != nil {
			wc.aside()
		}
	})
	return open
}

// biliUPLine is who made a video, as the lists' cards name them, with what
// follows them in a fainter tone.
func biliUPLine(c *ui.Context, name, after string) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		if name != "" {
			biliUPBadge(c)
			ui.Text(c, name).FontSize(13.5).TextColor(pal.muted).SingleLine().Shrink(1).MinWidth(0)
		}
		if after != "" {
			ui.Text(c, onOff(name != "", "· ", "")+after).FontSize(13.5).TextColor(pal.faint).SingleLine().Shrink(1).MinWidth(0)
		}
	})
}

// biliStatLine is how many watched, commented on and liked a video, each by
// its mark; a count of zero is left out.
func biliStatLine(c *ui.Context, view, danmaku, like int64) {
	ui.Row(c).Gap(16).AlignItems(ui.Center).Children(func() {
		stat := func(icon *ui.SVG, mark string, n int64) {
			if n <= 0 {
				return
			}
			ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
				if icon != nil {
					ui.Icon(c, icon).Size(13, 13).TextColor(pal.faint)
				} else {
					ui.Text(c, mark).FontSize(12).FontWeight(600).TextColor(pal.faint).SingleLine()
				}
				ui.Text(c, biliCount(n)).FontSize(13.5).TextColor(pal.faint).SingleLine()
			})
		}
		stat(iconPlay, "", view)
		stat(nil, "弹", danmaku)
		stat(iconHeart, "", like)
	})
}

// biliRankMedal is the color of the 排行榜 corner badge for idx: the top
// three in Bilibili's pink, orange and gold, the rest dark glass.
func biliRankMedal(idx int) ui.Color {
	switch idx {
	case 0:
		return pal.accent
	case 1:
		return ui.Hex("#ff9f43")
	case 2:
		return ui.Hex("#f5b82e")
	}
	return ui.RGBA(0, 0, 0, 0.62)
}

// biliRankCard is the video at place idx of 排行榜, the place on its cover's
// corner.
func (a *app) biliRankCard(c *ui.Context, b *biliApp, idx int, v bili.Video) {
	if a.biliWideCardView(c, b, biliWideCard{
		key: fmt.Sprintf("brank:%d:%s", idx, v.BVID), title: v.Title, cover: v.Cover, dur: v.Duration,
		mark: func() {
			ui.Row(c).Absolute().Top(0).Left(0).MinWidth(32).Height(28).PaddingX(8).Radius(10, 0, 10, 0).Center().
				Background(biliRankMedal(idx)).Children(func() {
				ui.Text(c, fmt.Sprint(idx+1)).FontSize(15).FontWeight(800).TextColor(white).SingleLine()
			})
		},
		foot: func() {
			biliUPLine(c, v.Owner.Name, v.TName)
			biliStatLine(c, v.Stat.View, v.Stat.Danmaku, v.Stat.Like)
		},
	}) {
		a.biliOpenVideo(v)
	}
}

func (a *app) biliSearchView(c *ui.Context, b *biliApp, p *biliPage) {
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	ui.Column(c.Key("bili-search-head-wrap")).FillWidth().Children(func() {
		ui.Row(c.Key("bili-search-head")).Height(44).Padding(0, inset+barGutter, 0, inset).Gap(22).AlignItems(ui.Center).Children(func() {
			tabs := []struct {
				idx   int
				key   string
				label string
			}{
				{biliSearchTabVideo, "video", "视频"},
				{biliSearchTabPGC, "pgc", "番剧/影视"},
				{biliSearchTabLive, "live", "直播"},
				{biliSearchTabUser, "user", "UP 主"},
			}
			for _, tb := range tabs {
				if a.biliUnderlineTab(c, "bsrch-tab:"+tb.key, tb.label, p.searchTab == tb.idx) && p.searchTab != tb.idx {
					p.searchTab = tb.idx
					a.biliLoadActiveSearchTab(p, false)
				}
			}
			ui.Spacer(c)
			ui.Text(c, fmt.Sprintf("「%s」的搜索结果", p.query)).FontSize(12.5).TextColor(pal.faint).SingleLine()
		})
		ui.Box(c).FillWidth().Height(1).Background(pal.hairline)
	})

	switch p.searchTab {
	case biliSearchTabPGC:
		a.biliPGCGrid(c, b, "search-pgc:"+p.query, p.pgcResults, "没有找到相关番剧或影视", func() {
			a.biliLoadSearchPGC(p, false)
		}, func() {
			a.biliLoadSearchPGC(p, len(p.pgcResults.items) == 0)
		})
	case biliSearchTabLive:
		a.biliLiveRoomGrid(c, b, "search-live:"+p.query, p.liveResults, "没有找到相关直播间", func() {
			a.biliLoadSearchLive(p, false)
		}, func() {
			a.biliLoadSearchLive(p, len(p.liveResults.items) == 0)
		})
	case biliSearchTabUser:
		a.biliSearchUsersList(c, b, p)
	default:
		a.biliVideoGrid(c, b, "search:"+p.query, p.results, "没有找到相关 B 站视频", func() {
			a.biliLoadSearch(p, false)
		}, func() {
			a.biliLoadSearch(p, len(p.results.items) == 0)
		})
	}
}

func (a *app) biliSearchUsersList(c *ui.Context, b *biliApp, p *biliPage) {
	l := p.userResults
	if l == nil {
		return
	}
	winW, _ := c.Size()
	inset := biliPageInset(winW)
	nItems := len(l.items)
	totalRows := nItems + 1
	l.list.KeepOffset = true
	l.list.Key = func(row int) any {
		if row == nItems {
			return "buser-foot"
		}
		return l.items[row].MID
	}
	ui.List(c.Key("bili-user-search:"+p.query), &l.list, totalRows, func(row int) {
		if row >= nItems-3 && l.hasMore && !l.loading && l.err == "" {
			a.biliLoadSearchUsers(p, false)
		}
		if row == nItems {
			ui.Column(c.Key("buser-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				if l.err != "" {
					a.biliErrorBanner(c, "search-user", l.err, func() { a.biliLoadSearchUsers(p, nItems == 0) })
					return
				}
				txt := ""
				switch {
				case l.loading:
					txt = "搜索 UP 主中…"
				case l.loaded && nItems == 0:
					txt = "没有找到相关 UP 主"
				case l.loaded && !l.hasMore:
					txt = "没有更多 UP 主了"
				}
				if txt != "" {
					ui.Text(c, txt).FontSize(12.5).TextColor(pal.faint)
				}
			})
			return
		}
		u := l.items[row]
		ui.Box(c).Padding(4, inset+barGutter, 4, inset).Children(func() {
			btn := ui.ButtonBase(c.Key(fmt.Sprintf("buser:%d", u.MID))).Row().FillWidth().Padding(12, 16).Gap(14).Radius(10).
				AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label(u.Name)
			if btn.Hovered() {
				btn.Background(pal.hover).Border(1, pal.cardHoverBd)
			} else {
				btn.Background(pal.raised).Border(1, pal.cardBorder)
			}
			btn.Children(func() {
				a.biliAvatar(c, b, u.Avatar, u.Name, 48)
				ui.Column(c).Gap(3).Grow(1).Shrink(1).MinWidth(0).Children(func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c, u.Name).FontSize(15).FontWeight(600).TextColor(onOff(btn.Hovered(), pal.accent, pal.text)).SingleLine()
						if u.Level > 0 {
							ui.Row(c).Height(18).PaddingX(5).Radius(4).AlignItems(ui.Center).Background(pal.pillBg).Children(func() {
								ui.Text(c, fmt.Sprintf("LV%d", u.Level)).FontSize(10).FontWeight(700).TextColor(pal.muted)
							})
						}
					})
					if u.Sign != "" {
						ui.Text(c, u.Sign).FontSize(12.5).TextColor(pal.muted).SingleLine()
					}
					ui.Text(c, fmt.Sprintf("粉丝 %s · 投稿 %d", biliCount(u.Fans), u.Videos)).FontSize(12).TextColor(pal.faint).SingleLine()
				})
			})
			if btn.Clicked() {
				a.biliOpenSpace(u.MID, u.Name, u.Avatar)
			}
		})
	}).Grow(1).Padding(8, 0, 0, 0)
}

// biliVideoGrid renders a responsive 3..5 column 16:9 video card grid matching
// bilibili.com's desktop feed rhythm and proportions.
func (a *app) biliVideoGrid(c *ui.Context, b *biliApp, key string, l *biliVideoList, emptyText string, onMore, onRetry func()) {
	if l == nil {
		return
	}
	w, _ := c.Size()
	inset := biliPageInset(w)
	inner := max(480, w-contentLeft-inset*2-barGutter)
	// Cards no narrower than biliCardMinW, as bilibili.com's: three across
	// a 1280 window, four on a wide one.
	cols := max(2, min(5, int((inner+biliCardGap)/(biliCardMinW+biliCardGap))))
	nCardRows := 0
	if len(l.items) > 0 {
		nCardRows = (len(l.items) + cols - 1) / cols
	}
	totalRows := nCardRows + 1
	l.list.KeepOffset = true
	l.list.Key = func(row int) any {
		if row == nCardRows {
			return "bili-foot"
		}
		return row
	}

	ui.List(c.Key("bili-grid:"+key), &l.list, totalRows, func(row int) {
		if row >= nCardRows-2 && l.hasMore && !l.loading && l.err == "" && onMore != nil {
			onMore()
		}
		if row == nCardRows {
			ui.Column(c.Key("bili-grid-foot")).Padding(16, inset, 32, inset).AlignItems(ui.Center).Children(func() {
				if l.err != "" {
					a.biliErrorBanner(c, key, l.err, onRetry)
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
		ui.Row(c).Padding(0, inset+barGutter, 36, inset).Gap(biliCardGap).AlignItems(ui.Start).Children(func() {
			for j := range cols {
				idx := start + j
				if idx < len(l.items) {
					a.biliVideoCard(c.Key(fmt.Sprintf("%d:%s", idx, l.items[idx].BVID)), b, l.items[idx]).Grow(1).Basis(0).MinWidth(0)
				} else {
					ui.Box(c).Grow(1).Basis(0).MinWidth(0)
				}
			}
		})
	}).Grow(1).Padding(6, 0, 0, 0)
}

// biliVideoCard renders an authentic bilibili.com 16:9 video card where clicking
// the cover/title plays the video and clicking the UP主 line enters UP Space.
func (a *app) biliVideoCard(c *ui.Context, b *biliApp, v bili.Video) ui.Element {
	wrap := ui.Column(c).AlignItems(ui.Stretch).Gap(8)
	wrap.Children(func() {
		mainBtn := ui.ButtonBase(c.Key("open")).Column().AlignItems(ui.Stretch).Justify(ui.Start).Gap(10).FocusRing(false).Label(v.Title)
		mainBtn.Children(func() {
			cover := ui.Box(c).AspectRatio(16.0 / 9.0).Radius(8).Clip().Background(pal.well)
			cover.Children(func() {
				if bmp := b.img.getSized(bili.ResizeImageURL(v.Cover, 672, 378), coverEdge); bmp != nil {
					ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover).Transition(coverFade)
				}
				if mainBtn.Hovered() {
					ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGBA(255, 255, 255, 0.06))
				}
				// Authentic bilibili.com bottom stats bar
				ui.Row(c).Absolute().Left(0).Right(0).Bottom(0).Padding(24, 8, 6, 8).Gap(10).AlignItems(ui.Center).
					Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.72), 180).Children(func() {
					ui.Row(c).Gap(3).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconPlay).Size(10, 10).TextColor(white)
						ui.Text(c, biliCount(v.Stat.View)).FontSize(11.5).FontWeight(500).TextColor(white).SingleLine()
					})
					if v.Stat.Danmaku > 0 {
						ui.Row(c).Gap(3).AlignItems(ui.Center).Children(func() {
							ui.Text(c, "弹").FontSize(10).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.85)).SingleLine()
							ui.Text(c, biliCount(v.Stat.Danmaku)).FontSize(11.5).FontWeight(500).TextColor(white).SingleLine()
						})
					}
					ui.Spacer(c)
					if v.Duration > 0 {
						ui.Text(c, biliClock(v.Duration)).FontSize(11.5).FontWeight(500).TextColor(white).SingleLine()
					}
				})
			})

			titleColor := pal.text
			if mainBtn.Hovered() {
				titleColor = pal.accent
			}
			ui.Box(c).MinHeight(44).Children(func() {
				ui.Text(c, v.Title).FontSize(15).FontWeight(500).LineHeight(1.45).TextColor(titleColor).MaxLines(2)
			})
		})
		if mainBtn.Clicked() {
			a.biliOpenVideo(v)
		}

		// Author + date row: clickable to jump straight to UP Space just like bilibili.com
		upRow := ui.ButtonBase(c.Key("up")).Row().Gap(5).AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).Label(biliFirstNonEmpty(v.Owner.Name, "UP主"))
		upColor := pal.faint
		if upRow.Hovered() && v.Owner.MID > 0 {
			upColor = pal.accent
		}
		upRow.Children(func() {
			if v.RcmdReason != "" {
				ui.Row(c).Height(18).PaddingX(5).Radius(4).AlignItems(ui.Center).Background(ui.Hex("#ff6600").Alpha(0.14)).Children(func() {
					ui.Text(c, v.RcmdReason).FontSize(10.5).FontWeight(600).TextColor(ui.Hex("#ff7f24")).SingleLine()
				})
			} else {
				biliUPBadge(c)
			}
			meta := v.Owner.Name
			when := ago(v.PubDate, time.Now())
			if when == "" {
				when = strings.TrimSpace(v.PubText)
			}
			if when != "" {
				if meta != "" {
					meta += " · " + when
				} else {
					meta = when
				}
			}
			ui.Text(c, meta).FontSize(13).TextColor(upColor).SingleLine().Grow(1).Shrink(1).MinWidth(0)
		})
		if upRow.Clicked() && v.Owner.MID > 0 {
			a.biliOpenSpace(v.Owner.MID, v.Owner.Name, v.Owner.Avatar)
		}
	})
	return wrap
}

func biliUPBadge(c *ui.Context) {
	ui.Box(c).Padding(1, 4).Radius(3).Border(1, pal.faint.Alpha(0.45)).Center().Children(func() {
		ui.Text(c, "UP").FontSize(9).FontWeight(700).TextColor(pal.faint).SingleLine()
	})
}

func (a *app) biliAvatar(c *ui.Context, b *biliApp, url, name string, size float32) {
	ui.Box(c).Size(size, size).Radius(size / 2).Clip().Background(pal.press).Center().Children(func() {
		if b != nil && b.img != nil && url != "" {
			if bmp := b.img.getSized(bili.ResizeImageURL(url, 160, 160), avatarEdge); bmp != nil {
				ui.Image(c, bmp).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
				return
			}
		}
		ch := "?"
		if r := []rune(strings.TrimSpace(name)); len(r) > 0 {
			ch = strings.ToUpper(string(r[0]))
		}
		ui.Text(c, ch).FontSize(size * 0.42).FontWeight(600).TextColor(pal.muted)
	})
}

func biliCount(n int64) string {
	if n < 0 {
		n = 0
	}
	if n >= 100000000 {
		return fmt.Sprintf("%.1f亿", float64(n)/1e8)
	}
	if n >= 10000 {
		return fmt.Sprintf("%.1f万", float64(n)/1e4)
	}
	return fmt.Sprint(n)
}

func biliClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int(d / time.Second)
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, (sec%3600)/60, sec%60)
	}
	return fmt.Sprintf("%02d:%02d", sec/60, sec%60)
}
