package app

import (
	"errors"
	"net/url"
	"strings"
	"time"

	"douyin/internal/dy"
	"douyin/internal/media"
	"douyin/internal/tiktok"
)

type platformSnapshot struct {
	pages    []*page
	stacks   map[*page][]*page
	me       dy.User
	signedIn bool
	mine     map[string]*page
	mineTab  string
}

// isTikTok tells whether TikTok's state is the live one: only in MyTikTok.
// Elsewhere Douyin's is, which MyHongguo leaves untouched under it.
func (a *app) isTikTok() bool {
	return a.mode == modeTikTok
}

func (a *app) ensureTikTokClient() *tiktok.Client {
	if a.tt != nil {
		return a.tt
	}
	c, err := tiktok.New()
	if err != nil {
		a.toast = "TikTok 初始化失败：" + err.Error()
		return nil
	}
	a.ttWeb.a = a
	c.SetWeb(&a.ttWeb)
	if a.proxyURL != "" {
		_ = c.SetProxy(a.proxyURL)
	}
	if a.ttRegion != "" {
		c.SetRegion(a.ttRegion, regionDefaultLang(a.ttRegion))
	}
	a.tt = c
	a.ttFeed = &page{title: "For You", next: c.Feed}
	a.ttFollow = &page{title: "关注", next: c.FollowFeed(), grid: true, restart: c.FollowFeed}
	a.ttLive = &page{title: "直播", next: c.LiveRooms(), grid: true, liveOnly: true, restart: c.LiveRooms, covers: liveCovers}
	return c
}

func regionDefaultLang(region string) string {
	switch strings.ToUpper(strings.TrimSpace(region)) {
	case "JP":
		return "ja-JP"
	case "KR":
		return "ko-KR"
	case "TW", "HK":
		return "zh-Hant"
	case "SG":
		return "zh-Hans"
	default:
		return "en"
	}
}

// applyProxySetting sets the shared overseas proxy for TikTok and YouTube;
// "" auto-detects the system proxy (internal/netproxy).
func (a *app) applyProxySetting(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if _, err := tiktok.ParseProxy(trimmed); err != nil {
		return err
	}
	if a.tt != nil {
		if err := a.tt.SetProxy(trimmed); err != nil {
			return err
		}
	}
	if a.yt != nil && a.yt.svc != nil {
		if err := a.yt.svc.SetProxy(trimmed); err != nil {
			return err
		}
	}
	if a.tv != nil && a.tv.svc != nil {
		if sp, ok := a.tv.svc.(interface{ SetProxy(string) error }); ok {
			if err := sp.SetProxy(trimmed); err != nil {
				return err
			}
		}
	}
	a.proxyURL = trimmed
	a.proxyDraft = trimmed
	return nil
}

func (a *app) applyTikTokRegion(region string) {
	region = strings.ToUpper(strings.TrimSpace(region))
	if region == "" {
		region = "US"
	}
	changed := a.ttRegion != "" && a.ttRegion != region
	a.ttRegion = region
	if a.tt != nil {
		a.tt.SetRegion(region, regionDefaultLang(region))
	}
	if changed && a.ttWeb.v != nil && !a.ttWeb.layout {
		a.ttWeb.destroy()
	}
}

// videoOptions is how the player fetches v: TikTok's with its headers and
// through its proxy, Douyin's as before.
func (a *app) videoOptions(v dy.Video) media.StreamOptions {
	if a.isTikTok() && a.tt != nil {
		return media.StreamOptions{Headers: a.tt.MediaHeaders(v), Client: a.tt.MediaClient()}
	}
	return media.StreamOptions{Headers: videoHeaders}
}

// liveOptions is videoOptions for a live room's stream.
func (a *app) liveOptions() media.StreamOptions {
	opts := media.StreamOptions{Headers: liveHeaders}
	if a.isTikTok() && a.tt != nil {
		opts.Client = a.tt.MediaClient()
	}
	return opts
}

// fetchImage routes cover/avatar downloads to the matching platform client so
// TikTok CDN images use the configured proxy, Referer, and cookies.
func (a *app) fetchImage(u string) ([]byte, error) {
	if strings.Contains(u, "tiktok") || (a.isTikTok() && a.tt != nil) {
		if c := a.tt; c != nil {
			return c.Image(u)
		}
	}
	if a.c != nil {
		return a.c.Image(u)
	}
	return nil, errors.New("image client unavailable")
}

// imageFailed tells, once a run, why a TikTok cover or avatar did not load:
// they come from abroad, and a grey grid alone says nothing of why.
func (a *app) imageFailed(err error) {
	if !a.isTikTok() || a.imgFailShown {
		return
	}
	a.imgFailShown = true
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		err = ue.Err // the address is long and says nothing
	}
	a.toast = "TikTok 图片没加载出来：" + err.Error()
}

// openActiveLogin launches the login flow for the currently active platform.
func (a *app) openActiveLogin() {
	if a.isTikTok() {
		a.openTikTokLogin()
		return
	}
	a.openLogin()
}

// buildTikTokMine constructs the "我的" tabs supported on TikTok (作品 / 喜欢 / 收藏).
func (a *app) buildTikTokMine(me dy.User) map[string]*page {
	if a.tt == nil || me.ID == "" {
		return nil
	}
	list := func(title string, from func() dy.Pager[dy.Video]) *page {
		return &page{title: title, next: from(), grid: true, restart: from, covers: portraitCovers}
	}
	posts := list("作品", func() dy.Pager[dy.Video] { return a.tt.Posts(me.ID) })
	posts.authorID = me.ID
	return map[string]*page{
		"作品": posts,
		"喜欢": list("喜欢", func() dy.Pager[dy.Video] { return a.tt.Liked(me.ID) }),
		"收藏": list("收藏", a.tt.Collected),
	}
}

// startTikTokLogin automatically restores a saved TikTok session from either
// TikTok/cookies.json or the shared WebView cookie store, then loads the account.
func (a *app) startTikTokLogin() {
	tt := a.tt
	if tt == nil {
		return
	}
	if tt.HasSession() {
		if a.isTikTok() {
			a.signedIn = true
		} else if a.ttSnap != nil {
			a.ttSnap.signedIn = true
		}
		a.loadTikTokAccount()
		return
	}
	// Check whether WebView2/WebKit already has a persisted TikTok session cookie.
	go func() {
		cs, err := a.ttWeb.Cookies()
		if err != nil || !tiktok.LoggedIn(cs) {
			return
		}
		_ = tt.SaveCookies(cs)
		a.post(func() {
			if a.isTikTok() {
				a.signedIn = true
			} else if a.ttSnap != nil {
				a.ttSnap.signedIn = true
			}
			a.loadTikTokAccount()
		})
	}()
}

// loadTikTokAccount fetches the signed-in TikTok account profile and populates
// the TikTok "我的" tabs (作品, 喜欢, 收藏).
func (a *app) loadTikTokAccount() {
	tt := a.tt
	if tt == nil {
		return
	}
	go func() {
		me, err := tt.Self()
		if err != nil && !errors.Is(err, tiktok.ErrNeedLogin) {
			// Retry once after a short pause on transient startup errors.
			time.Sleep(1200 * time.Millisecond)
			me, err = tt.Self()
		}
		if err != nil {
			a.post(func() {
				if errors.Is(err, tiktok.ErrNeedLogin) {
					if a.isTikTok() {
						a.signedIn = false
						a.me = dy.User{}
						a.mine = nil
					} else if a.ttSnap != nil {
						a.ttSnap.signedIn = false
						a.ttSnap.me = dy.User{}
						a.ttSnap.mine = nil
					}
				}
			})
			return
		}
		// By handle, so a failed /api/user/detail/ can fall back to the
		// profile page; the passport's name and zero counts otherwise stay.
		key := me.Handle
		if key == "" {
			key = me.ID
		}
		var perr error
		if key != "" {
			var full dy.User
			if full, perr = tt.Profile(key); perr == nil {
				if full.Name != "" {
					me.Name = full.Name
				}
				if full.Avatar != "" {
					me.Avatar = full.Avatar
				}
				if full.Handle != "" {
					me.Handle = full.Handle
				}
				me.Signature = full.Signature
				me.Following = full.Following
				me.Followers = full.Followers
				me.Liked = full.Liked
			}
		}
		a.post(func() {
			mine := a.buildTikTokMine(me)
			if a.isTikTok() {
				if perr != nil {
					a.toast = "TikTok 个人资料没取到，昵称和关注数可能不准：" + perr.Error()
				}
				a.signedIn = true
				a.me = me
				if mine != nil {
					a.mine = mine
					if a.mineTab == "" || a.mine[a.mineTab] == nil {
						a.mineTab = "作品"
					}
				}
			} else if a.ttSnap != nil {
				a.ttSnap.signedIn = true
				a.ttSnap.me = me
				if mine != nil {
					a.ttSnap.mine = mine
					a.ttSnap.mineTab = "作品"
				}
			}
		})

		// The accounts followed, atop 关注 as on Douyin (#19); after the
		// profile, so a long list does not hold it up.
		var us []dy.User
		var ferr error
		next := tt.Following()
		for {
			var batch []dy.User
			if batch, ferr = next(); ferr != nil || len(batch) == 0 {
				break
			}
			us = append(us, batch...)
		}
		a.post(func() {
			a.ttFollows, a.ttFollowMsg = us, ""
			if ferr != nil && len(us) == 0 {
				a.ttFollowMsg = "关注列表没载入：" + ferr.Error()
			}
		})
	}()
}

// swapVideoState trades the short-video surface's state (pages, account, and
// where writes go) between Douyin's and TikTok's, as switchMode enters or
// leaves MyTikTok, whose media it has released already. Leaving MyTikTok for
// MyHongguo brings Douyin's back too, so that Douyin's answers arriving there
// land in the live state, as isTikTok tells them.
func (a *app) swapVideoState(toTikTok bool) {
	snap := &platformSnapshot{
		pages:    a.pages,
		stacks:   a.stacks,
		me:       a.me,
		signedIn: a.signedIn,
		mine:     a.mine,
		mineTab:  a.mineTab,
	}
	if toTikTok {
		a.dySnap = snap
		tt := a.tt
		a.setLiked = tt.SetLiked
		a.setSaved = tt.SetSaved
		a.setMixSaved = nil // TikTok has no 合集
		a.setFollowed = tt.SetFollowed
		a.likeComment = tt.SetCommentLiked
		a.publishComment = tt.PublishComment
		a.uploadCommentImage = nil
		a.replies = tt.Replies
		a.fetchLiveRoom = tt.LiveRoom
		a.sendDanmaku = nil

		if a.ttSnap != nil && len(a.ttSnap.pages) > 0 {
			a.pages = a.ttSnap.pages
			a.stacks = a.ttSnap.stacks
			a.me = a.ttSnap.me
			a.signedIn = a.ttSnap.signedIn
			a.mine = a.ttSnap.mine
			a.mineTab = a.ttSnap.mineTab
		} else {
			a.pages = []*page{a.ttFeed}
			a.stacks = map[*page][]*page{}
			a.me = dy.User{}
			a.signedIn = false
			a.mine = nil
			a.mineTab = ""
		}
	} else {
		a.ttSnap = snap
		if a.c != nil {
			a.setLiked = a.c.SetLiked
			a.setSaved = a.c.SetSaved
			a.setFollowed = a.c.SetFollowed
			a.likeComment = a.c.SetCommentLiked
			a.publishComment = a.c.PublishComment
			a.uploadCommentImage = a.c.UploadCommentImage
			a.replies = a.c.Replies
			a.fetchLiveRoom = nil
			a.sendDanmaku = func(id string, at time.Duration, text string) error {
				if a.me.UID == "" {
					return errors.New("账号还没载入")
				}
				return a.c.SendDanmaku(id, a.me.UID, at, text)
			}
		}
		if a.dySnap != nil && len(a.dySnap.pages) > 0 {
			a.pages = a.dySnap.pages
			a.stacks = a.dySnap.stacks
			a.me = a.dySnap.me
			a.signedIn = a.dySnap.signedIn
			a.mine = a.dySnap.mine
			a.mineTab = a.dySnap.mineTab
		} else if a.home != nil {
			a.pages = []*page{a.home}
			a.stacks = map[*page][]*page{}
		}
	}
}
