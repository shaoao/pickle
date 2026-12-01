package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"douyin/internal/dy"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// settings are what the app keeps between launches: the choices of the
// settings dialog, and of the bar under the video that are the same ones
// (连播, the bullet comments, the definition, the volume). They live beside
// the login's cookies, and are saved as soon as one changes.
type settings struct {
	AutoNext       bool     `json:"autoNext"`
	SkipLive       bool     `json:"skipLive,omitempty"`
	Danmaku        bool     `json:"danmaku"`
	DanmakuSpeed   float64  `json:"danmakuSpeed,omitempty"`
	DanmakuSize    float32  `json:"danmakuSize,omitempty"`
	DanmakuWeight  int      `json:"danmakuWeight,omitempty"`
	DanmakuStroke  string   `json:"danmakuStroke,omitempty"`
	DanmakuOpacity float32  `json:"danmakuOpacity,omitempty"`
	DanmakuArea    float32  `json:"danmakuArea,omitempty"`
	DanmakuMerge   *bool    `json:"danmakuMerge,omitempty"` // nil or true folds repeats into one, as 来了×12
	DanmakuBlock   []string `json:"danmakuBlock,omitempty"` // words whose bullet comments are not shown
	Quality        string   `json:"quality"`                // "" or 智能 for Douyin's pick
	LiveQuality    string   `json:"liveQuality,omitempty"`  // "" or 智能 for live default
	Volume         float64  `json:"volume"`
	PlaybackSpeed  float64  `json:"playbackSpeed"`
	Muted          bool     `json:"muted"`
	AutoUpdate     bool     `json:"autoUpdate"`
	Theme          string   `json:"theme,omitempty"` // "", "light", or "dark"
	Mode           string   `json:"mode,omitempty"`
	HGDirect       *bool    `json:"hgDirect,omitempty"`
	HGSignerURL    string   `json:"hgSignerURL,omitempty"`
	HGSignerToken  string   `json:"hgSignerToken,omitempty"`
	ProxyURL       string   `json:"proxyUrl,omitempty"`     // TikTok's proxy, http(s):// or socks5://; "" finds the system's
	TikTokRegion   string   `json:"tiktokRegion,omitempty"` // e.g. "US", "JP", "GB"
	Subtitles      *bool    `json:"subtitles,omitempty"`    // nil or true shows WebVTT subtitles on TikTok
	SubTranslate   *bool    `json:"subTranslate,omitempty"` // nil or true translates non-Chinese subtitles to Chinese
	SeeThrough     float64  `json:"seeThrough,omitempty"`   // the pinned window's and 小窗's 透明度, 0 to maxSeeThrough
	// Disliked are the videos marked 不感兴趣, by ID: they are skipped as
	// pages load, so a feed that offers one again shows it no more
	// (2026-12-02). Douyin's web API has no 不感兴趣 of its own.
	Disliked []string `json:"disliked,omitempty"`
}

func (s settings) equal(other settings) bool {
	d1, d2 := true, true
	if s.HGDirect != nil {
		d1 = *s.HGDirect
	}
	if other.HGDirect != nil {
		d2 = *other.HGDirect
	}
	eqBoolPtr := func(a, b *bool, def bool) bool {
		va, vb := def, def
		if a != nil {
			va = *a
		}
		if b != nil {
			vb = *b
		}
		return va == vb
	}
	return s.AutoNext == other.AutoNext &&
		s.SkipLive == other.SkipLive &&
		s.Danmaku == other.Danmaku &&
		s.DanmakuSpeed == other.DanmakuSpeed &&
		s.DanmakuSize == other.DanmakuSize &&
		s.DanmakuWeight == other.DanmakuWeight &&
		s.DanmakuStroke == other.DanmakuStroke &&
		s.DanmakuOpacity == other.DanmakuOpacity &&
		s.DanmakuArea == other.DanmakuArea &&
		eqBoolPtr(s.DanmakuMerge, other.DanmakuMerge, true) &&
		slices.Equal(s.DanmakuBlock, other.DanmakuBlock) &&
		s.Quality == other.Quality &&
		s.LiveQuality == other.LiveQuality &&
		s.Volume == other.Volume &&
		s.PlaybackSpeed == other.PlaybackSpeed &&
		s.Muted == other.Muted &&
		s.AutoUpdate == other.AutoUpdate &&
		s.Theme == other.Theme &&
		s.Mode == other.Mode &&
		d1 == d2 &&
		s.HGSignerURL == other.HGSignerURL &&
		s.HGSignerToken == other.HGSignerToken &&
		s.ProxyURL == other.ProxyURL &&
		s.TikTokRegion == other.TikTokRegion &&
		eqBoolPtr(s.Subtitles, other.Subtitles, true) &&
		eqBoolPtr(s.SubTranslate, other.SubTranslate, true) &&
		s.SeeThrough == other.SeeThrough &&
		slices.Equal(s.Disliked, other.Disliked)
}

// defaultSettings are a first launch's. HGDirect stays nil so unmarshaling
// cannot mutate a shared pointer and absent values default to true.
var defaultSettings = settings{Danmaku: true, Volume: 1, PlaybackSpeed: 1, AutoUpdate: true}

// settingsFile is where they are kept; "" without a configuration
// directory, as in a test.
func settingsFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "Douyin", "settings.json")
}

// loadSettings reads the settings, the defaults for what is not there, and
// puts them in place.
func (a *app) loadSettings(file string) {
	s := defaultSettings
	if b, err := os.ReadFile(file); err == nil {
		json.Unmarshal(b, &s) // a damaged file leaves the defaults
	} else if !errors.Is(err, os.ErrNotExist) {
		a.toast = "设置没读出来：" + err.Error()
	}
	hgDirect := true
	if s.HGDirect != nil {
		hgDirect = *s.HGDirect
	}
	a.autoNext, a.dmOff, a.quality, a.liveQuality, a.upd.auto = s.AutoNext, !s.Danmaku, s.Quality, s.LiveQuality, s.AutoUpdate
	a.setSkipLive(s.SkipLive)
	a.setDanmakuStyle(danmakuStyle{
		Speed:   s.DanmakuSpeed,
		Size:    s.DanmakuSize,
		Weight:  s.DanmakuWeight,
		Stroke:  s.DanmakuStroke,
		Opacity: s.DanmakuOpacity,
		Area:    s.DanmakuArea,
	})
	a.dmMergeOff = s.DanmakuMerge != nil && !*s.DanmakuMerge
	a.setDanmakuBlock(s.DanmakuBlock)
	a.orbit.theme = s.Theme
	a.mode = parseAppMode(s.Mode)
	a.hgDirect = hgDirect
	a.hgSignerURL = strings.TrimSpace(s.HGSignerURL)
	a.hgSignerToken = strings.TrimSpace(s.HGSignerToken)
	a.applyThemeSource()
	a.setVolume(s.Volume, s.Muted)
	a.setSpeed(s.PlaybackSpeed)
	a.subtitlesOff = s.Subtitles != nil && !*s.Subtitles
	a.subTranslateOff = s.SubTranslate != nil && !*s.SubTranslate
	a.seeThrough = min(maxSeeThrough, max(0, s.SeeThrough))
	a.applyTikTokRegion(s.TikTokRegion)
	if s.ProxyURL != "" {
		if err := a.applyProxySetting(s.ProxyURL); err != nil {
			a.toast = "代理设置无效：" + err.Error()
		}
	}
	a.disliked = make(map[string]bool, len(s.Disliked))
	for _, id := range s.Disliked {
		if id != "" {
			a.disliked[id] = true
		}
	}
	a.settingsFile, a.saved = file, a.current()
}

// current is the settings as they are now.
func (a *app) current() settings {
	hgDirect := a.hgDirect
	dm := a.danmakuStyle()
	region := a.ttRegion
	if region == "" || region == "US" {
		region = ""
	}
	var subs, subTr, dmMerge *bool
	if a.dmMergeOff {
		f := false
		dmMerge = &f
	}
	if a.subtitlesOff {
		f := false
		subs = &f
	}
	if a.subTranslateOff {
		f := false
		subTr = &f
	}
	return settings{
		AutoNext:       a.autoNext,
		SkipLive:       a.skipLive,
		Danmaku:        !a.dmOff,
		DanmakuSpeed:   dm.Speed,
		DanmakuSize:    dm.Size,
		DanmakuWeight:  dm.Weight,
		DanmakuStroke:  dm.Stroke,
		DanmakuOpacity: dm.Opacity,
		DanmakuArea:    dm.Area,
		DanmakuMerge:   dmMerge,
		DanmakuBlock:   a.dmBlock,
		Quality:        a.quality,
		LiveQuality:    a.liveQuality,
		Volume:         a.volume,
		PlaybackSpeed:  a.playSpeed(),
		Muted:          a.muted,
		AutoUpdate:     a.upd.auto,
		Theme:          a.orbit.theme,
		Mode:           a.mode.String(),
		HGDirect:       &hgDirect,
		HGSignerURL:    strings.TrimSpace(a.hgSignerURL),
		HGSignerToken:  strings.TrimSpace(a.hgSignerToken),
		ProxyURL:       a.proxyURL,
		TikTokRegion:   region,
		Subtitles:      subs,
		SubTranslate:   subTr,
		SeeThrough:     a.seeThrough,
		Disliked:       a.dislikedIDs(),
	}
}

// dislikedIDs is 不感兴趣's videos in a settled order, so that the settings
// compare equal from one frame to the next and save only on a change.
func (a *app) dislikedIDs() []string {
	if len(a.disliked) == 0 {
		return nil
	}
	ids := make([]string, 0, len(a.disliked))
	for id := range a.disliked {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// saveSettings writes the settings once they changed, as each frame ends.
func (a *app) saveSettings() {
	s := a.current()
	if a.settingsFile == "" || s.equal(a.saved) {
		return
	}
	a.saved = s
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := a.settingsFile + ".tmp"
	err := os.MkdirAll(filepath.Dir(a.settingsFile), 0o755)
	if err == nil {
		err = os.WriteFile(tmp, b, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, a.settingsFile)
	}
	if err != nil {
		a.toast = "设置没存上：" + err.Error()
	}
}

// qualityChoices are the settings dialog's definitions, Douyin's pick first.
var qualityChoices = []string{"智能", "4K", "2K", "1080P", "720P", "540P"}

// settingsPage is a page of the settings, which the dialog's side lists.
type settingsPage int

const (
	settingsPlay settingsPage = iota
	settingsDanmaku
	settingsHongguo
	settingsTV
	settingsKeys
	settingsAccount
	settingsUpdate
)

var settingsPageNames = [...]string{"播放", "弹幕", "红果短剧", "MyTV", "快捷键", "账号", "更新"}

// openSettings opens the settings on page p rather than the mode's own.
func (a *app) openSettings(p settingsPage) {
	a.settingsOpen, a.settingsWasOpen, a.settingsPage = true, true, p
}

// settingsDialog is the settings, over the window while open: its pages
// listed down the side, the one chosen beside them in cards of rows. It
// opens on the mode's own page.
func (a *app) settingsDialog(c *ui.Context) {
	if a.settingsOpen && !a.settingsWasOpen {
		switch a.mode {
		case modeHongguo:
			a.settingsPage = settingsHongguo
		case modeTVBox:
			a.settingsPage = settingsTV
		default:
			a.settingsPage = settingsPlay
		}
	}
	// The signer's fields apply as they lose focus, the page or the dialog
	// closing with them.
	urlFocused, tokFocused := c.Focused(a.hgSignerURLBox), c.Focused(a.hgSignerTokenBox)
	if (a.hgSignerURLFocused && !urlFocused || a.hgSignerTokenFocused && !tokFocused) && a.hg != nil && a.hgConfig() != a.hg.cfg {
		a.reconfigureHG()
	}
	a.hgSignerURLFocused, a.hgSignerTokenFocused = urlFocused, tokFocused
	if a.settingsOpen && !a.settingsWasOpen {
		a.settingsIn = true
	}
	_, winH := c.Size()
	ui.DialogBase(c.Key("settings"), &a.settingsOpen, func(back, panel ui.Element) {
		// The dialog fades and lifts into place: nothing at all on the frame
		// it opens, at its size a fifth of a second later.
		t := panel.AnimateTo("settings-in", 1, ui.Animation{
			Duration: 220 * time.Millisecond,
			Ease:     func(x float32) float32 { return 1 - (1-x)*(1-x)*(1-x) },
		})
		if a.settingsIn {
			panel.Jump("settings-in", 0)
			t, a.settingsIn = 0, false
		}
		back.Background(ui.RGBA(0, 0, 0, 0.45*t))
		panel.Width(720).Height(min(520, winH-48)).Radius(14).Clip().Background(pal.popover).
			Border(1, pal.popoverBd).Shadow(0, 10, 30, -6, pal.cardShadow).Label("设置").
			Opacity(t).Translate(0, (1-t)*12).Scale(0.98+0.02*t, 0.98+0.02*t)
		// Window theme leaves Background transparent for the native video hole;
		// restore an opaque background inside the dialog so ui.Select popups do
		// not render transparent over the rows behind them.
		dlgTheme := *c.Theme()
		dlgTheme.Background = pal.popover
		ui.Themed(c, &dlgTheme).Grow(1).Background(ui.Transparent).Children(func() {
			ui.Row(c).Grow(1).AlignItems(ui.Stretch).Children(func() {
				ui.Column(c.Key("settings-nav")).Width(172).Padding(22, 12, 22, 12).Gap(2).
					Background(onOff(pal.dark, pal.raised, pal.bg)).Role(ui.RoleTabList).Children(func() {
					ui.Text(c, "设置").FontSize(17).FontWeight(700).TextColor(pal.strong).Padding(0, 10, 14, 10)
					for i, name := range settingsPageNames {
						p := settingsPage(i)
						if p == settingsAccount && a.c == nil && a.mode != modeYouTube && a.mode != modeRenren {
							continue
						}
						on := p == a.settingsPage
						b := ui.ButtonBase(c.Key("settings-nav-" + name)).Role(ui.RoleTab).AccessSelected(on).Label(name).
							Height(36).PaddingX(12).Radius(8).AlignItems(ui.Center).Justify(ui.Start).FocusRing(false).
							Cursor(ui.CursorPointer)
						bg := ui.Transparent
						switch {
						case on:
							bg = pal.press
						case b.Hovered() || b.FocusVisible():
							bg = pal.hover
						}
						slide := ui.Animation{Duration: 180 * time.Millisecond}
						b.Background(b.AnimateColor("nav-bg", bg, slide))
						// The chosen page's label steps out a little, the bar
						// beside it growing in from nothing.
						labelX := b.AnimateTo("nav-x", onOff(on, float32(6), 0), slide)
						barH := b.AnimateTo("nav-bar", onOff(on, float32(16), 0), slide)
						b.Children(func() {
							ui.Box(c).Width(2).Height(barH).Radius(1).Background(pal.accent)
							ui.Text(c, name).FontSize(14).FontWeight(onOff(on, 600, 400)).
								TextColor(b.AnimateColor("nav-fg", onOff(on, pal.strong, pal.muted), slide)).
								Translate(labelX, 0)
						})
						if b.Clicked() {
							a.settingsPage = p
						}
					}
				})
				ui.Box(c).Width(1).Background(pal.hairline)
				ui.Column(c).Grow(1).MinWidth(0).Padding(22, 16, 0, 28).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Padding(0, barGutter, 0, 0).Margin(0, 0, 16, 0).Children(func() {
						ui.Text(c, settingsPageNames[a.settingsPage]).FontSize(15).FontWeight(700).TextColor(pal.strong).Grow(1)
						if iconButton(c.Key("close"), iconClose, 16, pal.muted, "关闭设置").Clicked() {
							a.settingsOpen = false
						}
					})
					page := ui.Scroll(c.Key(fmt.Sprint("settings-page", a.settingsPage))).Grow(1).Padding(0, barGutter, 24, 0)
					pt := page.AnimateTo("page-in", 1, ui.Animation{
						Duration: 200 * time.Millisecond,
						Ease:     func(x float32) float32 { return 1 - (1-x)*(1-x) },
					})
					if a.settingsSeen != a.settingsPage {
						a.settingsSeen, pt = a.settingsPage, 0
						page.Jump("page-in", 0)
					}
					page.Translate(0, (1-pt)*10).Opacity(pt).Children(func() {
						a.settingsBody(c)
					})
				})
			})
		})
	})
	if a.settingsWasOpen && !a.settingsOpen {
		a.hgSignerURLFocused, a.hgSignerTokenFocused = false, false
		if a.hg != nil && a.hgConfig() != a.hg.cfg {
			a.reconfigureHG()
		}
	}
	a.settingsWasOpen = a.settingsOpen
}

// settingsBody is the rows of the page chosen, in cards.
func (a *app) settingsBody(c *ui.Context) {
	rows := 0 // in the card being built, each after the first under a line
	group := func(title string, body func()) {
		if title != "" {
			ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(pal.faint).Margin(18, 4, 8, 4)
		}
		ui.Column(c).Radius(14).Background(pal.hover).Border(1, pal.hairline).Clip().Children(func() {
			rows = 0
			body()
		})
	}
	row := func(label, note string, control func()) {
		if rows > 0 {
			ui.Box(c).Height(1).Background(pal.hairline)
		}
		rows++
		r := ui.Row(c).Gap(16).AlignItems(ui.Center).MinHeight(52).Padding(10, 16, 10, 16)
		r.Background(r.AnimateColor("row-bg", onOff(r.Hovered(), pal.press, ui.Transparent),
			ui.Animation{Duration: 140 * time.Millisecond}))
		r.Children(func() {
			ui.Column(c).Gap(3).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				ui.Text(c, label).FontSize(14).TextColor(pal.text)
				if note != "" {
					ui.Text(c, note).FontSize(12).TextColor(pal.faint)
				}
			})
			if control != nil {
				control()
			}
		})
	}
	field := func(key string, box *ui.Handle, text *string, placeholder, label string) {
		ui.Row(c.Key(key+"-wrap")).Width(230).Height(32).PaddingX(10).Radius(8).AlignItems(ui.Center).
			Background(pal.searchTint).Border(1, onOff(c.Focused(*box), pal.focusBorder, pal.searchBorder)).Children(func() {
			in := ui.TextInputBase(c.Key(key), text).Bind(box).Grow(1).Placeholder(placeholder).FontSize(12.5).Label(label)
			if in.Submitted() {
				a.reconfigureHG()
				a.toast = "已应用红果签名配置"
			}
		})
	}
	switch a.settingsPage {
	case settingsPlay:
		q := a.quality
		if q == "" {
			q = "智能"
		}
		group("", func() {
			row("连播", "播完自动下一个", func() { ui.Switch(c.Key("autoNext"), &a.autoNext).Label("连播开关") })
			row("跳过直播", "推荐、关注等视频流自动跳过直播间（「直播」页不受影响）", func() {
				on := a.skipLive
				if ui.Switch(c.Key("skipLive"), &on).Label("跳过直播开关").Changed() {
					a.setSkipLive(on)
				}
			})
			row("全局倍速", "切换及重启后保留，直播除外", func() {
				labels := make([]string, len(speeds))
				for i, speed := range speeds {
					labels[i] = fmt.Sprintf("%gx", speed)
				}
				label := fmt.Sprintf("%gx", a.playSpeed())
				if ui.Select(c.Key("playbackSpeed"), &label, labels).Width(120).Label("全局倍速选择").Changed() {
					for i, choice := range labels {
						if label == choice {
							a.setSpeed(speeds[i])
							break
						}
					}
				}
			})
			row("清晰度", "智能：按网速自动选择", func() {
				if ui.Select(c.Key("quality"), &q, qualityChoices).Width(120).Label("清晰度").Changed() {
					a.setQuality(q)
				}
			})
		})
		group("窗口", func() {
			row("透明度", "窗口置顶和小窗时生效，也可按 "+seeThroughKeyName+" 或右键置顶按钮", func() {
				tenths := math.Round(a.seeThrough * 10) // whole steps: a step of 0.1 snaps 0.7 down to 0.6
				ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
					if ui.Slider(c.Key("seeThrough"), &tenths, 0, maxSeeThrough*10).Step(1).Width(160).Label("窗口透明度").Changed() {
						a.setSeeThrough(tenths / 10)
					}
					ui.Text(c, fmt.Sprintf("%d%%", int(math.Round(a.seeThrough*100)))).FontSize(13).TextColor(pal.muted).Width(36)
				})
			})
		})
		if a.isTikTok() || a.mode == modeYouTube {
			subOn := !a.subtitlesOff
			trOn := !a.subTranslateOff
			group("字幕", func() {
				row("显示字幕", "自动加载并显示视频多语言字幕", func() {
					if ui.Switch(c.Key("subtitles"), &subOn).Label("显示字幕开关").Changed() {
						a.subtitlesOff = !subOn
					}
				})
				row("字幕自动译为中文", "外语字幕自动翻译为中文显示", func() {
					if ui.Switch(c.Key("subTranslate"), &trOn).Label("字幕自动译为中文开关").Changed() {
						a.subTranslateOff = !trOn
					}
				})
			})
		}
	case settingsDanmaku:
		on := !a.dmOff
		group("", func() {
			row("显示弹幕", "", func() {
				if ui.Switch(c.Key("danmaku"), &on).Label("显示弹幕开关").Changed() {
					a.dmOff = !on
				}
			})
		})
		merge := !a.dmMergeOff
		group("过滤", func() {
			row("合并重复弹幕", "同一句在飞过屏幕期间只出一条，显示成「来了×12」", func() {
				if ui.Switch(c.Key("dmMerge"), &merge).Label("合并重复弹幕开关").Changed() {
					a.dmMergeOff = !merge
				}
			})
			row("屏蔽词", "弹幕里有这些词就不显示，只存在这台电脑上", func() {
				ui.Row(c.Key("dmBlock-wrap")).Width(230).Height(32).PaddingX(10).Radius(8).AlignItems(ui.Center).
					Background(pal.searchTint).Border(1, onOff(c.Focused(a.dmBlockBox), pal.focusBorder, pal.searchBorder)).Children(func() {
					in := ui.TextInputBase(c.Key("dmBlock"), &a.dmBlockText).Bind(&a.dmBlockBox).Grow(1).Placeholder("输入词，回车添加").FontSize(12.5).Label("添加屏蔽词")
					if in.Submitted() && strings.TrimSpace(a.dmBlockText) != "" {
						a.setDanmakuBlock(append(slices.Clone(a.dmBlock), a.dmBlockText))
						a.dmBlockText = ""
					}
				})
			})
			if len(a.dmBlock) == 0 {
				return
			}
			ui.Row(c.Key("dmBlock-list")).Wrap().Gap(6).Padding(0, 16, 14, 16).Children(func() {
				for i, w := range a.dmBlock {
					b := ui.ButtonBase(c.Key("dmBlock:"+w)).Row().Height(26).PaddingX(10).Gap(5).Radius(13).AlignItems(ui.Center).
						FocusRing(false).Label("移除屏蔽词 "+w).Border(1, pal.hairline)
					b.Background(onOff(b.Hovered() || b.FocusVisible(), pal.press, pal.pillBg))
					b.Children(func() {
						ui.Text(c, w).FontSize(12.5).TextColor(pal.text).SingleLine()
						ui.Icon(c, iconClose).Size(10, 10).TextColor(pal.muted)
					})
					if b.Clicked() {
						a.setDanmakuBlock(slices.Delete(slices.Clone(a.dmBlock), i, i+1))
					}
				}
			})
		})
		dm := a.danmakuStyle()
		styleRow := func(key, title, label string, labels []string, set func(v string)) {
			row(title, "", func() {
				if ui.Select(c.Key(key), &label, labels).Width(120).Label("弹幕" + title).Changed() {
					set(label)
					a.setDanmakuStyle(dm)
				}
			})
		}
		group("样式", func() {
			styleRow("dmStroke", "描边", dmLabelFor(dmStrokeChoices, dm.Stroke, "重墨"), dmChoiceLabels(dmStrokeChoices), func(v string) {
				dm.Stroke = dmValueFor(dmStrokeChoices, v, defaultDanmakuStyle.Stroke)
			})
			styleRow("dmSize", "字号", dmLabelFor(dmSizeChoices, dm.Size, "标准"), dmChoiceLabels(dmSizeChoices), func(v string) {
				dm.Size = dmValueFor(dmSizeChoices, v, defaultDanmakuStyle.Size)
			})
			styleRow("dmWeight", "字重", dmLabelFor(dmWeightChoices, dm.Weight, "粗体"), dmChoiceLabels(dmWeightChoices), func(v string) {
				dm.Weight = dmValueFor(dmWeightChoices, v, defaultDanmakuStyle.Weight)
			})
			styleRow("dmOpacity", "不透明度", dmLabelFor(dmOpacityChoices, dm.Opacity, "100%"), dmChoiceLabels(dmOpacityChoices), func(v string) {
				dm.Opacity = dmValueFor(dmOpacityChoices, v, defaultDanmakuStyle.Opacity)
			})
			styleRow("dmArea", "显示区域", dmLabelFor(dmAreaChoices, dm.Area, "半屏"), dmChoiceLabels(dmAreaChoices), func(v string) {
				dm.Area = dmValueFor(dmAreaChoices, v, defaultDanmakuStyle.Area)
			})
			styleRow("dmSpeed", "速度", dmLabelFor(dmSpeedChoices, dm.Speed, "1x"), dmChoiceLabels(dmSpeedChoices), func(v string) {
				dm.Speed = dmValueFor(dmSpeedChoices, v, defaultDanmakuStyle.Speed)
			})
		})
	case settingsHongguo:
		group("", func() {
			row("绕过系统代理", "红果接口和视频直连", func() {
				if ui.Switch(c.Key("hgDirect"), &a.hgDirect).Label("红果直连开关").Changed() {
					a.reconfigureHG()
				}
			})
			row("匿名设备", "出问题时可以重置", func() {
				b := ui.Button(c.Key("hg-reset-device"), onOff(a.hgResetBusy, "重置中…", "重置"))
				if a.hgResetBusy {
					b.Disabled(true)
				} else if b.Clicked() {
					a.resetHGDevice()
				}
			})
		})
		group("签名服务", func() {
			row("地址", "留空使用内置签名", func() {
				field("hgSignerURL", &a.hgSignerURLBox, &a.hgSignerURL, "https://...", "红果签名服务地址")
			})
			row("Token", "可选", func() {
				field("hgSignerToken", &a.hgSignerTokenBox, &a.hgSignerToken, "Token", "红果签名服务 Token")
			})
		})
	case settingsTV:
		a.tvSettings(c, group, row)
	case settingsKeys:
		for _, g := range keyGroups {
			group(g.title, func() {
				for _, k := range g.keys {
					row(k.what, "", func() {
						ui.Row(c).Height(26).PaddingX(10).Radius(6).AlignItems(ui.Center).Background(pal.raised).Border(1, pal.hairline).Children(func() {
							ui.Text(c, k.name).FontSize(12.5).FontWeight(600).TextColor(pal.text).SingleLine()
						})
					})
				}
			})
		}
	case settingsAccount:
		if a.mode == modeRenren {
			r := a.ensureRR()
			who := "没登录"
			if r.signedIn {
				who = rrFirstNonEmpty(r.account.Nickname, "已登录")
				if r.account.IsVIP {
					who += " · VIP"
				}
			}
			group("", func() {
				row("人人视频账号", who, func() {
					if !r.signedIn {
						if ui.Button(c.Key("rr-settings-login"), "登录人人视频").Clicked() {
							a.settingsOpen = false
							a.rrOpenLogin()
						}
					} else if ui.Button(c.Key("rr-settings-logout"), "退出登录").Clicked() {
						a.settingsOpen = false
						a.rrLogout()
					}
				})
			})
			return
		}
		if a.mode == modeYouTube {
			y := a.ensureYT()
			who := "没登录"
			if y.signedIn {
				who = ytFirstNonEmpty(y.account.Name, y.account.Handle, "已登录")
			}
			group("", func() {
				row("YouTube 账号", who, func() {
					if !y.signedIn {
						if ui.Button(c.Key("yt-settings-login"), "登录 YouTube").Clicked() {
							a.settingsOpen = false
							a.ytOpenLogin()
						}
					} else if ui.Button(c.Key("yt-settings-logout"), "退出登录").Clicked() {
						a.settingsOpen = false
						a.ytLogout()
					}
				})
			})
			group("海外网络代理（TikTok / YouTube 共用）", func() {
				row("代理", "留空自动检测系统代理，支持 http:// 与 socks5://", func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.TextInput(c.Key("proxyUrl"), &a.proxyDraft).Width(176).Height(28).
							Placeholder("自动（系统代理）").Label("海外网络代理")
						if ui.Button(c.Key("proxyApply"), "应用").Clicked() {
							if err := a.applyProxySetting(a.proxyDraft); err != nil {
								a.toast = err.Error()
							} else if a.proxyURL == "" {
								a.toast = "海外代理改回自动检测系统代理"
							} else {
								a.toast = "海外代理已生效：" + a.proxyURL
							}
						}
					})
				})
			})
			break
		}
		who := "没登录"
		if a.signedIn {
			who = a.me.Name
		}
		acctLabel := onOff(a.isTikTok(), "TikTok 账号", "抖音账号")
		group("", func() {
			row(acctLabel, who, func() {
				if !a.signedIn {
					loginLabel := onOff(a.isTikTok(), "登录 TikTok", "扫码登录")
					if ui.Button(c.Key("login"), loginLabel).Clicked() {
						a.settingsOpen = false
						if a.isTikTok() {
							a.openTikTokLogin()
						} else {
							a.openLogin()
						}
					}
				} else if ui.Button(c.Key("logout"), "退出登录").Clicked() {
					a.settingsOpen = false
					if a.isTikTok() && a.tt != nil {
						_ = a.tt.Logout()
						clearTikTokWebCookies()
						a.signedIn = false
						a.me = dy.User{}
						a.mine = nil
						a.mineTab = ""
						a.ttFollows, a.ttFollowMsg = nil, ""
						a.ttWeb.destroy()
						a.toast = "已退出 TikTok"
					} else {
						a.logout()
					}
				}
			})
		})
		if !a.isTikTok() { // the rest is TikTok's alone
			break
		}
		regionChoice := a.ttRegion
		if regionChoice == "" {
			regionChoice = "US"
		}
		regionChoices := []string{"US", "JP", "GB", "SG", "KR", "TW"}
		group("海外网络（TikTok / YouTube 共用）", func() {
			row("代理", "给 TikTok / YouTube 共用；留空自动用系统代理，支持 http:// 与 socks5://", func() {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.TextInput(c.Key("proxyUrl"), &a.proxyDraft).Width(176).Height(28).
						Placeholder("自动（系统代理）").Label("TikTok 代理")
					if ui.Button(c.Key("proxyApply"), "应用").Clicked() {
						if err := a.applyProxySetting(a.proxyDraft); err != nil {
							a.toast = err.Error()
						} else if a.proxyURL == "" {
							a.toast = "TikTok 改回自动用系统代理"
						} else {
							a.toast = "TikTok 代理已生效：" + a.proxyURL
						}
					}
				})
			})
			row("TikTok 区域", "设置请求语言与地区提示", func() {
				if ui.Select(c.Key("ttRegion"), &regionChoice, regionChoices).Width(92).Label("TikTok 区域").Changed() {
					a.applyTikTokRegion(regionChoice)
					if a.isTikTok() && a.ttFeed != nil {
						a.refresh(a.ttFeed)
					}
				}
			})
		})
	case settingsUpdate:
		version := "开发版"
		if v := mygo.App.Version(); v != "" {
			version = "版本 " + v
		}
		u := &a.upd
		if u.check == nil {
			group("", func() { row(version, "这个版本不是正式打包的，不能自动更新", nil) })
			return
		}
		status := ""
		switch {
		case u.checking:
			status = "正在检查…"
		case u.busy && u.progress < 1:
			status = "正在下载 " + percent(u.progress)
		case u.busy:
			status = "正在安装，装好后自动重启"
		case u.err != "":
			status = u.err
		case u.found != nil:
			status = "发现新版本 v" + u.found.Version
		case u.checkErr != "":
			status = u.checkErr
		case u.latest:
			status = "已是最新版本"
		}
		group("", func() {
			row(version, status, func() {
				if u.found != nil && !u.busy {
					if ui.Button(c.Key("install"), "查看更新").Clicked() {
						a.settingsOpen = false
						u.dialogOpen = true
					}
					return
				}
				b := ui.Button(c.Key("check"), "检查更新")
				if u.checking || u.busy {
					b.Disabled(true)
				} else if b.Clicked() {
					a.checkUpdate(true)
				}
			})
			row("自动检查更新", "启动时及每 6 小时", func() { ui.Switch(c.Key("autoUpdate"), &u.auto).Label("自动检查更新") })
		})
	}
}
