package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"douyin/internal/media"
	"douyin/internal/yt"
)

type stubYTService struct {
	mu sync.Mutex

	homeFn       func(ctx context.Context, cont string) (yt.FeedPage, error)
	topicFn      func(ctx context.Context, channelID, cont string) (yt.FeedPage, error)
	subsFn       func(ctx context.Context, cont string) (yt.FeedPage, error)
	libraryFn    func(ctx context.Context, browseID, cont string) (yt.FeedPage, error)
	ownersFn     func(items []yt.Video)
	searchFn     func(ctx context.Context, query, cont string) (yt.FeedPage, error)
	suggestFn     func(ctx context.Context, query string) ([]string, error)
	watchFn       func(ctx context.Context, videoID string) (*yt.WatchSession, error)
	watchDetailFn func(ctx context.Context, videoID, channelID string, needPage bool) (yt.VideoDetail, error)
	fetchTextFn   func(ctx context.Context, rawURL string) (string, error)
	commentsFn    func(ctx context.Context, token string) (yt.CommentPage, error)
	channelFn    func(ctx context.Context, channelID, cont string) (yt.ChannelInfo, error)
	fetchSubFn   func(ctx context.Context, track yt.SubtitleTrack) ([]yt.SubtitleCue, error)
	transSubFn   func(ctx context.Context, cues []yt.SubtitleCue, targetLang string) ([]yt.SubtitleCue, error)
	setLikedFn   func(ctx context.Context, videoID string, like bool) error
	setSubFn     func(ctx context.Context, channelID string, sub bool) error
	watchLatFn   func(ctx context.Context, videoID string) error
	startLoginFn func(ctx context.Context) (yt.DeviceAuthCode, error)
	pollLoginFn  func(ctx context.Context, deviceCode string) (yt.DeviceAuthPollResult, error)
	logoutFn     func() error
	accountFn    func(ctx context.Context) (yt.Account, error)

	hasSession   bool
	fastReady    bool
	mediaClient  *http.Client
	account      yt.Account
	proxies      []string
	likedCalls   int
	subCalls     int
	signedJSURL  string
	signedSTS    int
}

func (s *stubYTService) Home(ctx context.Context, cont string) (yt.FeedPage, error) {
	s.mu.Lock()
	fn := s.homeFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, cont)
	}
	return yt.FeedPage{}, nil
}

func (s *stubYTService) TopicFeed(ctx context.Context, channelID, cont string) (yt.FeedPage, error) {
	s.mu.Lock()
	fn := s.topicFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, channelID, cont)
	}
	return yt.FeedPage{}, nil
}

func (s *stubYTService) Subscriptions(ctx context.Context, cont string) (yt.FeedPage, error) {
	s.mu.Lock()
	fn := s.subsFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, cont)
	}
	return yt.FeedPage{}, nil
}

func (s *stubYTService) FillOwners(_ context.Context, items []yt.Video) {
	s.mu.Lock()
	fn := s.ownersFn
	s.mu.Unlock()
	if fn != nil {
		fn(items)
	}
}

func (s *stubYTService) LibraryFeed(ctx context.Context, browseID, cont string) (yt.FeedPage, error) {
	s.mu.Lock()
	fn := s.libraryFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, browseID, cont)
	}
	return yt.FeedPage{}, nil
}

func (s *stubYTService) Search(ctx context.Context, query, cont string) (yt.FeedPage, error) {
	s.mu.Lock()
	fn := s.searchFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, query, cont)
	}
	return yt.FeedPage{}, nil
}

func (s *stubYTService) Suggest(ctx context.Context, query string) ([]string, error) {
	s.mu.Lock()
	fn := s.suggestFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, query)
	}
	return nil, nil
}

func (s *stubYTService) Watch(ctx context.Context, videoID string) (*yt.WatchSession, error) {
	s.mu.Lock()
	fn := s.watchFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, videoID)
	}
	return &yt.WatchSession{VideoID: videoID}, nil
}

func (s *stubYTService) WatchDetail(ctx context.Context, videoID, channelID string, needPage bool) (yt.VideoDetail, error) {
	s.mu.Lock()
	fn := s.watchDetailFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, videoID, channelID, needPage)
	}
	return yt.VideoDetail{}, nil
}

func (s *stubYTService) SetSigning(jsURL string, sts int) {
	s.mu.Lock()
	s.signedJSURL = jsURL
	s.signedSTS = sts
	if sts > 0 {
		s.fastReady = true
	}
	s.mu.Unlock()
}

func (s *stubYTService) FastWatchReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fastReady
}

func (s *stubYTService) Comments(ctx context.Context, token string) (yt.CommentPage, error) {
	s.mu.Lock()
	fn := s.commentsFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, token)
	}
	return yt.CommentPage{}, nil
}

func (s *stubYTService) Channel(ctx context.Context, channelID, cont string) (yt.ChannelInfo, error) {
	s.mu.Lock()
	fn := s.channelFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, channelID, cont)
	}
	return yt.ChannelInfo{ID: channelID}, nil
}

func (s *stubYTService) FetchSubtitles(ctx context.Context, track yt.SubtitleTrack) ([]yt.SubtitleCue, error) {
	s.mu.Lock()
	fn := s.fetchSubFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, track)
	}
	return nil, nil
}

func (s *stubYTService) TranslateSubtitles(ctx context.Context, cues []yt.SubtitleCue, targetLang string) ([]yt.SubtitleCue, error) {
	s.mu.Lock()
	fn := s.transSubFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, cues, targetLang)
	}
	return cues, nil
}

func (s *stubYTService) SetLiked(ctx context.Context, videoID string, like bool) error {
	s.mu.Lock()
	s.likedCalls++
	fn := s.setLikedFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, videoID, like)
	}
	return nil
}

func (s *stubYTService) SetSubscribed(ctx context.Context, channelID string, sub bool) error {
	s.mu.Lock()
	s.subCalls++
	fn := s.setSubFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, channelID, sub)
	}
	return nil
}

func (s *stubYTService) AddToWatchLater(ctx context.Context, videoID string) error {
	s.mu.Lock()
	fn := s.watchLatFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, videoID)
	}
	return nil
}

func (s *stubYTService) StartDeviceLogin(ctx context.Context) (yt.DeviceAuthCode, error) {
	s.mu.Lock()
	fn := s.startLoginFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return yt.DeviceAuthCode{
		DeviceCode:      "dev-1",
		UserCode:        "ABC-DEF-GHI",
		VerificationURL: "https://www.google.com/device",
		ActivateURL:     "https://www.youtube.com/activate?user_code=ABC-DEF-GHI",
		ExpiresIn:       1800,
		Interval:        1,
	}, nil
}

func (s *stubYTService) PollDeviceLogin(ctx context.Context, deviceCode string) (yt.DeviceAuthPollResult, error) {
	s.mu.Lock()
	fn := s.pollLoginFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, deviceCode)
	}
	acc := yt.Account{Name: "YouTube Tester", Handle: "@yttester"}
	s.mu.Lock()
	s.hasSession = true
	s.account = acc
	s.mu.Unlock()
	return yt.DeviceAuthPollResult{Status: yt.DeviceAuthSuccess, Message: "登录成功", Account: acc}, nil
}

func (s *stubYTService) Logout() error {
	s.mu.Lock()
	s.hasSession = false
	s.account = yt.Account{}
	fn := s.logoutFn
	s.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return nil
}

func (s *stubYTService) HasSession() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasSession
}

func (s *stubYTService) CurrentAccount() yt.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account
}

func (s *stubYTService) Account(ctx context.Context) (yt.Account, error) {
	s.mu.Lock()
	fn, acc := s.accountFn, s.account
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return acc, nil
}

func (s *stubYTService) SetProxy(raw string) error {
	s.mu.Lock()
	s.proxies = append(s.proxies, raw)
	s.mu.Unlock()
	return nil
}

func (s *stubYTService) MediaClient() *http.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mediaClient
}
func (s *stubYTService) MediaHeaders() map[string]string {
	return map[string]string{"Origin": "https://www.youtube.com"}
}
func (s *stubYTService) Image(context.Context, string) ([]byte, error)     { return nil, nil }
func (s *stubYTService) FetchText(ctx context.Context, rawURL string) (string, error) {
	s.mu.Lock()
	fn := s.fetchTextFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, rawURL)
	}
	return "", nil
}
func (s *stubYTService) HomeSigning(context.Context) (yt.PageSigning, error) {
	return yt.PageSigning{}, nil
}
func (s *stubYTService) WaaCreate(context.Context) (*yt.BotGuardChallenge, error) {
	return &yt.BotGuardChallenge{}, nil
}
func (s *stubYTService) WaaGenerateIT(context.Context, string, string) (string, int, error) {
	return "it", 43200, nil
}

func waitYTPost(t *testing.T, a *app, tt *ui.Tester, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for {
			select {
			case fn := <-a.posted:
				fn()
			default:
				goto drained
			}
		}
	drained:
		tt.Frame()
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for YouTube async state")
}

func TestYTModeSwitchLazyInitAndPersistence(t *testing.T) {
	initCalls := 0
	svc := &stubYTService{
		homeFn: func(context.Context, string) (yt.FeedPage, error) {
			return yt.FeedPage{
				Items: []yt.Video{{
					ID:           "M7lc1UVf-VE",
					Title:        "YouTube Developers Live",
					Author:       "Google for Developers",
					ChannelID:    "UC_x5XG1OV2P6uZZ5FSM9Ttw",
					DurationText: "22:16",
					ViewText:     "100万次观看",
				}},
			}, nil
		},
	}
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 64),
		settingsFile: settingsPath,
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service {
			initCalls++
			return svc
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })

	tt.Frame()
	if a.yt != nil || initCalls != 0 {
		t.Fatalf("expected lazy YT init in Douyin mode, got yt=%v calls=%d", a.yt, initCalls)
	}

	// Cmd+5 enters MyYouTube mode.
	tt.Key(ui.Cmd, ui.Key5)
	waitYTPost(t, a, tt, func() bool {
		return a.yt != nil && a.yt.home.loaded && len(a.yt.home.items) == 1
	})
	if a.mode != modeYouTube || a.windowTitle() != "Pickle · YouTube" || a.brandLogo() != youtubeLogo {
		t.Fatalf("mode=%v title=%q logo=%v", a.mode, a.windowTitle(), a.brandLogo())
	}
	if p := paletteFor(true, modeYouTube); p.accent != youtubeAccent {
		t.Fatalf("modeYouTube dark accent = %v, want %v", p.accent, youtubeAccent)
	}
	if p := paletteFor(false, modeYouTube); p.accent != youtubeAccent {
		t.Fatalf("modeYouTube light accent = %v, want %v", p.accent, youtubeAccent)
	}
	if initCalls != 1 {
		t.Fatalf("initCalls = %d, want 1", initCalls)
	}
	if !tt.HasText("YouTube Developers Live") {
		t.Fatalf("expected home video card rendered, texts=%q", tt.Texts())
	}

	// Verify persistence of mode="youtube".
	a2 := &app{}
	a2.loadSettings(settingsPath)
	if a2.mode != modeYouTube {
		t.Fatalf("reloaded mode = %v, want modeYouTube", a2.mode)
	}
}

func TestYTDirectVideoURLOpensSABRPlayerWithSubtitlesAndChapters(t *testing.T) {
	opened := &biliOpenedPlayers{}
	svc := &stubYTService{
		watchFn: func(_ context.Context, videoID string) (*yt.WatchSession, error) {
			return &yt.WatchSession{
				VideoID:         videoID,
				ServerABRURL:    "https://rr1.googlevideo.com/videoplayback?n=rawN",
				UstreamerConfig: []byte("cfg"),
				ClientVersion:   "2.20261129.00.00",
				Formats: []yt.Format{
					{Itag: 137, MimeType: "video/mp4", Codecs: "avc1.640028", Height: 1080, Width: 1920, FPS: 30, Bitrate: 2500000, IsVideo: true},
					{Itag: 140, MimeType: "audio/mp4", Codecs: "mp4a.40.2", Bitrate: 128000, AudioChannels: 2, IsAudio: true},
				},
				Subtitles: []yt.SubtitleTrack{
					{Lang: "en", Name: "English", BaseURL: "https://www.youtube.com/api/timedtext?v=" + videoID},
				},
				Detail: yt.VideoDetail{
					Video: yt.Video{
						ID:          videoID,
						Title:       "SABR Pure Go Demo",
						Author:      "Demo Channel",
						ChannelID:   "UCdemo123",
						DurationSec: 300,
					},
					SubCountText:    "120万订阅",
					LikesText:       "5.2万",
					FullDescription: "0:00 Intro\n1:30 Architecture",
					Chapters: []yt.Chapter{
						{Title: "Intro", StartSec: 0},
						{Title: "Architecture", StartSec: 90},
					},
					Related: []yt.Video{
						{ID: "dQw4w9WgXcQ", Title: "Related Track", Author: "Other", DurationText: "3:33"},
					},
					CommentsToken: "tok_cm_1",
				},
			}, nil
		},
		commentsFn: func(_ context.Context, tok string) (yt.CommentPage, error) {
			return yt.CommentPage{
				TotalText: "42",
				Items: []yt.Comment{
					{ID: "c1", Author: "Alice", Text: "Awesome native playback!", Likes: "18"},
				},
			}, nil
		},
		fetchSubFn: func(_ context.Context, _ yt.SubtitleTrack) ([]yt.SubtitleCue, error) {
			return []yt.SubtitleCue{
				{Start: 0, End: 5 * time.Second, Text: "Hello YouTube"},
			}, nil
		},
		transSubFn: func(_ context.Context, cues []yt.SubtitleCue, targetLang string) ([]yt.SubtitleCue, error) {
			out := make([]yt.SubtitleCue, len(cues))
			for i, c := range cues {
				c.Translated = "你好 YouTube"
				out[i] = c
			}
			return out, nil
		},
	}

	dir := t.TempDir()
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(dir, "settings.json"),
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service { return svc },
		prepareYTSABR: func(_ context.Context, _ yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return strings.Replace(ws.ServerABRURL, "rawN", "solvedN", 1), []byte("po-token-bytes"), nil
		},
		openYTStream: func(_ context.Context, rawURL string, opts media.StreamOptions, _ bool) (players, error) {
			fp := &fakeHGVideoPlayer{
				url:    rawURL,
				opts:   opts,
				dur:    5 * time.Minute,
				volume: 1,
				speed:  1,
			}
			opened.add(fp)
			return players{vp: fp}, nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })

	a.switchMode(modeYouTube)
	tt.Frame()

	// Searching a youtu.be URL opens the watch page directly instead of search results.
	a.ytSearch("https://youtu.be/M7lc1UVf-VE?t=10")
	waitYTPost(t, a, tt, func() bool {
		return opened.len() == 1 &&
			a.yt.player != nil &&
			len(a.yt.player.subCues) == 1 &&
			a.yt.player.subCues[0].Translated == "你好 YouTube" &&
			a.yt.player.comments.loaded
	})

	fp := opened.at(0)
	if fp.opts.SABR == nil {
		t.Fatal("expected SABR stream options")
	}
	if !strings.Contains(fp.opts.SABR.StreamingURL, "n=solvedN") {
		t.Fatalf("unexpected SABR StreamingURL: %q", fp.opts.SABR.StreamingURL)
	}
	if string(fp.opts.SABR.PoToken) != "po-token-bytes" {
		t.Fatalf("unexpected PoToken: %q", string(fp.opts.SABR.PoToken))
	}
	if fp.opts.SABR.Video.Itag != 137 || fp.opts.SABR.Audio == nil || fp.opts.SABR.Audio.Itag != 140 {
		t.Fatalf("unexpected SABR tracks: video=%+v audio=%+v", fp.opts.SABR.Video, fp.opts.SABR.Audio)
	}
	if fp.opts.SABR.OnMintPo == nil || fp.opts.SABR.OnReload == nil {
		t.Fatal("expected OnMintPo and OnReload callbacks wired")
	}

	// Verify bilingual subtitles and watch metadata render.
	tt.Frame()
	if !tt.HasText("SABR Pure Go Demo") || !tt.HasText("你好 YouTube") || !tt.HasText("Hello YouTube") {
		t.Fatalf("expected title and bilingual subtitles rendered, texts=%q", tt.Texts())
	}

	// Switch to Chapters and Comments drawer tabs and render cleanly.
	a.yt.player.drawerTab = ytDrawerTabChapters
	tt.Frame()
	if !tt.HasText("Architecture") {
		t.Fatalf("expected chapter title rendered, texts=%q", tt.Texts())
	}
	a.yt.player.drawerTab = ytDrawerTabComments
	tt.Frame()
	if !tt.HasText("Awesome native playback!") {
		t.Fatalf("expected comment rendered, texts=%q", tt.Texts())
	}

	// Switching mode away suspends playback while preserving player stack page.
	a.switchMode(modeDouyin)
	tt.Frame()
	if a.yt.player.pl.vp != nil {
		t.Fatal("expected ytSuspend to release active player on mode switch")
	}
	if top := a.yt.top(); top == nil || top.kind != ytPagePlayer {
		t.Fatalf("expected player page kept on stack, top=%+v", top)
	}

	// Escape on YouTube player closes popovers first, then pops back.
	a.switchMode(modeYouTube)
	waitYTPost(t, a, tt, func() bool { return opened.len() == 2 })
	a.yt.player.qualityOpen = true
	a.escape()
	if a.yt.player.qualityOpen || len(a.yt.stack) != 1 {
		t.Fatalf("first escape should close popover only: open=%v stack=%d", a.yt.player.qualityOpen, len(a.yt.stack))
	}
	a.escape()
	if len(a.yt.stack) != 0 || a.yt.player != nil {
		t.Fatalf("second escape should pop player: stack=%d player=%v", len(a.yt.stack), a.yt.player)
	}
}

func TestYTProxyPropagationAndDeviceOAuthLogin(t *testing.T) {
	var pollCount int
	var openedMu sync.Mutex
	var openedURL string
	allowSuccess := make(chan struct{})
	svc := &stubYTService{
		pollLoginFn: func(_ context.Context, code string) (yt.DeviceAuthPollResult, error) {
			pollCount++
			select {
			case <-allowSuccess:
				return yt.DeviceAuthPollResult{
					Status:  yt.DeviceAuthSuccess,
					Message: "登录成功",
					Account: yt.Account{Name: "YouTube Tester", Handle: "@yttester"},
				}, nil
			default:
				return yt.DeviceAuthPollResult{Status: yt.DeviceAuthWaiting, Message: "等待授权"}, nil
			}
		},
		channelFn: func(_ context.Context, cid, _ string) (yt.ChannelInfo, error) {
			return yt.ChannelInfo{
				ID:           cid,
				Name:         "Veritasium",
				Handle:       "@veritasium",
				SubCountText: "1600万订阅",
				Videos: []yt.Video{
					{ID: "abc12345678", Title: "Physics Deep Dive", Author: "Veritasium", ChannelID: cid},
				},
			}, nil
		},
	}
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 64),
		newYTService: func(yt.Config) yt.Service { return svc },
		openExternalURL: func(rawURL string) error {
			openedMu.Lock()
			openedURL = rawURL
			openedMu.Unlock()
			return nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })

	a.switchMode(modeYouTube)
	tt.Frame()

	// Shared overseas proxy propagates to YouTube service.
	if err := a.applyProxySetting("http://127.0.0.1:10808"); err != nil {
		t.Fatalf("applyProxySetting: %v", err)
	}
	svc.mu.Lock()
	gotProxies := append([]string(nil), svc.proxies...)
	svc.mu.Unlock()
	if len(gotProxies) == 0 || gotProxies[len(gotProxies)-1] != "http://127.0.0.1:10808" {
		t.Fatalf("expected proxy propagated to yt.Service, got %v", gotProxies)
	}

	// Zero-friction Device OAuth2 login flow: open modal -> click browser button -> auto-poll login.
	a.yt.authPollInterval = 15 * time.Millisecond
	a.ytOpenLogin()
	waitYTPost(t, a, tt, func() bool {
		return a.yt.loginOpen && a.yt.authUserCode == "ABC-DEF-GHI" && a.yt.authQRBmp != nil
	})
	if err := tt.Click("一键前往浏览器登录"); err != nil {
		t.Fatalf("click 一键前往浏览器登录: %v", err)
	}
	waitYTPost(t, a, tt, func() bool {
		openedMu.Lock()
		defer openedMu.Unlock()
		return strings.Contains(openedURL, "user_code=ABC-DEF-GHI") && a.yt.authBrowserOpened
	})
	close(allowSuccess)
	waitYTPost(t, a, tt, func() bool {
		return a.yt.signedIn && a.yt.account.Name == "YouTube Tester" && !a.yt.loginOpen
	})

	// Open channel and subscribe.
	a.ytOpenChannel("UCHnyfMqiRRG1u-2MsSQLbXA", "Veritasium", "")
	waitYTPost(t, a, tt, func() bool {
		top := a.yt.top()
		return top != nil && top.channel != nil && top.channel.loaded && len(top.channel.videos.items) == 1
	})
	if !tt.HasText("Physics Deep Dive") {
		t.Fatalf("expected channel video rendered, texts=%q", tt.Texts())
	}
	a.ytToggleChannelSubscribe(a.yt.top().channel)
	waitYTPost(t, a, tt, func() bool { return a.yt.top().channel.info.Subscribed })

	a.ytLogout()
	waitYTPost(t, a, tt, func() bool { return !a.yt.signedIn })
}

func TestYTPlayerSignerAndIIFEHelpers(t *testing.T) {
	sample := `var _yt_player={};(function(g){var window=this;function helper(x){return x}var Kza=function(a,b,c){var u=new Foo(a);u.set("alr","yes");return u};function other(){return 1}})(_yt_player);`
	if got := findYTPlayerSignerName(sample); got != "Kza" {
		t.Fatalf("findYTPlayerSignerName = %q, want Kza", got)
	}
	body, err := unwrapYTPlayerIIFE(sample)
	if err != nil {
		t.Fatalf("unwrapYTPlayerIIFE error: %v", err)
	}
	if strings.HasPrefix(body, "var window=this;") {
		t.Fatalf("expected var window=this; stripped, got %q", body)
	}
	if !strings.Contains(body, `u.set("alr","yes")`) {
		t.Fatalf("unwrapped body missing signer: %q", body)
	}
}

// TestYTLiveIntegration runs live end-to-end checks against real YouTube over
// the configured/system overseas proxy when YT_LIVE=1 is set.
func TestYTLiveIntegration(t *testing.T) {
	if os.Getenv("YT_LIVE") != "1" {
		t.Skip("set YT_LIVE=1 to run live YouTube integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	c := yt.New(yt.Config{ProfileDir: t.TempDir()})

	home, err := c.Home(ctx, "")
	if err != nil || len(home.Items) == 0 {
		t.Fatalf("Home: err=%v items=%d", err, len(home.Items))
	}
	t.Logf("Home: %d items (first=%q)", len(home.Items), home.Items[0].Title)

	sugs, err := c.Suggest(ctx, "golang")
	if err != nil || len(sugs) == 0 {
		t.Fatalf("Suggest: err=%v sugs=%v", err, sugs)
	}
	t.Logf("Suggest: %v", sugs[:min(3, len(sugs))])

	srch, err := c.Search(ctx, "Go programming language", "")
	if err != nil || len(srch.Items) == 0 {
		t.Fatalf("Search: err=%v items=%d", err, len(srch.Items))
	}
	t.Logf("Search: %d items (first=%q)", len(srch.Items), srch.Items[0].Title)

	ws, err := c.Watch(ctx, "M7lc1UVf-VE")
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	vFmt, aFmt := yt.PickFormats(ws.Formats, 0, true, false)
	if ws.ServerABRURL == "" || len(ws.UstreamerConfig) == 0 || vFmt == nil || aFmt == nil {
		t.Fatalf("Watch missing SABR fields: url=%v cfg=%d v=%+v a=%+v", ws.ServerABRURL != "", len(ws.UstreamerConfig), vFmt, aFmt)
	}
	t.Logf("Watch: title=%q video=%dp(itag=%d) audio=itag=%d subs=%d related=%d commentsTok=%v js=%q",
		ws.Detail.Title, vFmt.Height, vFmt.Itag, aFmt.Itag, len(ws.Subtitles), len(ws.Detail.Related), ws.Detail.CommentsToken != "", ws.PlayerJSURL)

	// Verify live player_es6 base.js signer extraction.
	if ws.PlayerJSURL == "" {
		t.Fatal("missing PlayerJSURL from watch page")
	}
	jsCode, err := c.FetchText(ctx, ws.PlayerJSURL)
	if err != nil {
		t.Fatalf("FetchText(PlayerJSURL): %v", err)
	}
	signer := findYTPlayerSignerName(jsCode)
	if signer == "" {
		t.Fatalf("findYTPlayerSignerName returned empty on live base.js (%d bytes)", len(jsCode))
	}
	if _, err := unwrapYTPlayerIIFE(jsCode); err != nil {
		t.Fatalf("unwrapYTPlayerIIFE failed on live base.js: %v", err)
	}
	t.Logf("Live base.js (%d bytes): signer=%q IIFE unwrapped OK", len(jsCode), signer)

	// Verify BotGuard challenge endpoint (either embedded or via WaaCreate).
	bg := ws.BgChallenge
	if bg == nil {
		bg, err = c.WaaCreate(ctx)
		if err != nil {
			t.Fatalf("WaaCreate: %v", err)
		}
	}
	if bg.Program == "" || bg.GlobalName == "" {
		t.Fatalf("incomplete BotGuard challenge: %+v", bg)
	}
	t.Logf("BotGuard challenge OK: global=%q programLen=%d interpURL=%q", bg.GlobalName, len(bg.Program), bg.InterpreterURL)

	// Verify Comments fetch.
	if ws.Detail.CommentsToken != "" {
		cp, err := c.Comments(ctx, ws.Detail.CommentsToken)
		if err != nil || len(cp.Items) == 0 {
			t.Fatalf("Comments: err=%v items=%d", err, len(cp.Items))
		}
		t.Logf("Comments: %d items (first=%q: %q)", len(cp.Items), cp.Items[0].Author, cp.Items[0].Text[:min(40, len(cp.Items[0].Text))])
	}

	// Verify Channel fetch.
	if ws.Detail.ChannelID != "" {
		ch, err := c.Channel(ctx, ws.Detail.ChannelID, "")
		if err != nil || len(ch.Videos) == 0 {
			t.Fatalf("Channel: err=%v videos=%d", err, len(ch.Videos))
		}
		t.Logf("Channel: name=%q subs=%q videos=%d", ch.Name, ch.SubCountText, len(ch.Videos))
	}

	// Verify Subtitles fetch + Chinese translation.
	if len(ws.Subtitles) > 0 {
		cues, err := c.FetchSubtitles(ctx, ws.Subtitles[0])
		if err != nil || len(cues) == 0 {
			t.Fatalf("FetchSubtitles: err=%v cues=%d", err, len(cues))
		}
		sample := cues[:min(3, len(cues))]
		translated, err := c.TranslateSubtitles(ctx, sample, "zh-CN")
		if err != nil {
			t.Fatalf("TranslateSubtitles: %v", err)
		}
		t.Logf("Subtitles: fetched=%d translated[0]=%q -> %q", len(cues), translated[0].Text, translated[0].Translated)
	}
}

func TestYTWatchBelowStageScrollAndStageHeight(t *testing.T) {
	var lyrics strings.Builder
	lyrics.WriteString("Film Noir out now\n\nLyrics:\n")
	for i := 1; i <= 50; i++ {
		lyrics.WriteString("Love is just a film noir line " + strings.Repeat("x", 24) + "\n")
	}
	lyrics.WriteString("FINAL_LYRIC_LINE_MARKER")

	svc := &stubYTService{
		watchFn: func(_ context.Context, vid string) (*yt.WatchSession, error) {
			return &yt.WatchSession{
				VideoID:         vid,
				ServerABRURL:    "https://rr1.googlevideo.com/videoplayback?n=rawN",
				UstreamerConfig: []byte("cfg"),
				Formats: []yt.Format{
					{Itag: 137, MimeType: `video/mp4; codecs="avc1.640028"`, Codecs: "avc1.640028", Width: 1920, Height: 1080, FPS: 24, Bitrate: 3_000_000, IsVideo: true},
					{Itag: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, Codecs: "mp4a.40.2", AudioChannels: 2, Bitrate: 128_000, IsAudio: true},
				},
				Detail: yt.VideoDetail{
					Video: yt.Video{
						ID:          vid,
						Title:       "Haute & Freddy - Film Noir (Official Music Video)",
						Author:      "Haute & Freddy",
						ChannelID:   "UCtest123",
						ViewText:    "60万次观看",
						PublishText: "1个月前",
					},
					SubCountText:    "9.38万位订阅者",
					LikesText:       "1.2万",
					FullDescription: lyrics.String(),
				},
			}, nil
		},
	}

	dir := t.TempDir()
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(dir, "settings.json"),
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service { return svc },
		prepareYTSABR: func(_ context.Context, _ yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return ws.ServerABRURL, []byte("po"), nil
		},
		openYTStream: func(_ context.Context, rawURL string, opts media.StreamOptions, _ bool) (players, error) {
			if opts.SABR == nil || opts.SABR.OnSolveN == nil {
				t.Errorf("expected OnSolveN wired on SABRSource")
			}
			return players{vp: &fakeHGVideoPlayer{url: rawURL, opts: opts, dur: 4 * time.Minute, volume: 1, speed: 1}}, nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })

	a.switchMode(modeYouTube)
	tt.Frame()
	a.ytOpenVideo(yt.Video{ID: "FeBhLqueQKY", Title: "Haute & Freddy - Film Noir"})
	waitYTPost(t, a, tt, func() bool {
		return a.yt.player != nil && a.yt.player.detail.FullDescription != ""
	})
	tt.Frame()

	// Collapsed state: click the description, as B 站's, to expand.
	if a.yt.player.descOpen {
		t.Fatal("expected description collapsed initially")
	}
	if err := tt.Click("简介"); err != nil {
		t.Fatalf("click 简介: %v", err)
	}
	tt.Frame()

	if !a.yt.player.descOpen {
		t.Fatal("expected description expanded after clicking 简介")
	}

	subRect, ok := tt.Find("简介")
	if !ok {
		t.Fatalf("expected the description under the stage, texts=%q", tt.Texts())
	}
	// The description sits below yt-stage, so subRect.Y proves yt-stage was not crushed.
	if subRect.Y < 360 {
		t.Fatalf("expected yt-stage preserved above below-stage (subRect.Y >= 360), got Y=%.1f", subRect.Y)
	}
	if a.yt.player.belowScroll.MaxY <= 0 {
		t.Fatalf("expected expanded below-stage description to be scrollable (MaxY > 0), got MaxY=%.1f",
			a.yt.player.belowScroll.MaxY)
	}

	// Wheel scroll down over below-stage and verify scroll offset advances.
	cx := subRect.X + 40
	cy := subRect.Y + 40
	tt.Scroll(cx, cy, 0, -240)
	tt.Frame()
	if a.yt.player.belowScroll.Y <= 0 {
		tt.Scroll(cx, cy, 0, 240)
		tt.Frame()
	}
	if a.yt.player.belowScroll.Y <= 0 {
		t.Fatalf("expected wheel scroll to advance belowScroll.Y > 0, got Y=%.1f MaxY=%.1f",
			a.yt.player.belowScroll.Y, a.yt.player.belowScroll.MaxY)
	}
	t.Logf("below-stage verified: subRect.Y=%.1f scrollY=%.1f scrollMaxY=%.1f", subRect.Y, a.yt.player.belowScroll.Y, a.yt.player.belowScroll.MaxY)

	// Scroll back to top and collapse by clicking the description again.
	a.yt.player.belowScroll.Y = 0
	tt.Frame()
	if err := tt.Click("简介"); err != nil {
		t.Fatalf("click 简介: %v", err)
	}
	tt.Frame()
	if a.yt.player.descOpen {
		t.Fatal("expected description collapsed after clicking 简介 again")
	}
}

// Clicking the progress bar seeks: its handler once asked a stale element for
// its bounds, which panicked, so every click and drag was dropped.
func TestYTProgressBarClickSeeks(t *testing.T) {
	var fp *fakeHGVideoPlayer
	svc := &stubYTService{
		watchFn: func(_ context.Context, videoID string) (*yt.WatchSession, error) {
			return &yt.WatchSession{
				VideoID:         videoID,
				ServerABRURL:    "https://rr1.googlevideo.com/videoplayback",
				UstreamerConfig: []byte("cfg"),
				Formats: []yt.Format{
					{Itag: 137, MimeType: "video/mp4", Codecs: "avc1.640028", Height: 1080, Width: 1920, FPS: 30, IsVideo: true},
				},
				Detail: yt.VideoDetail{Video: yt.Video{ID: videoID, Title: "Seek", DurationSec: 1000}},
			}, nil
		},
	}
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(t.TempDir(), "settings.json"),
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service { return svc },
		prepareYTSABR: func(_ context.Context, _ yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return ws.ServerABRURL, nil, nil
		},
		openYTStream: func(context.Context, string, media.StreamOptions, bool) (players, error) {
			fp = &fakeHGVideoPlayer{dur: 1000 * time.Second, volume: 1, speed: 1}
			return players{vp: fp}, nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })
	a.switchMode(modeYouTube)
	a.ytOpenVideo(yt.Video{ID: "M7lc1UVf-VE"})
	waitYTPost(t, a, tt, func() bool { return a.yt.player.pl.vp != nil })

	if err := tt.Click("进度"); err != nil {
		t.Fatal(err)
	}
	if len(fp.seeks) != 1 || (fp.seeks[0]-500*time.Second).Abs() > 5*time.Second {
		t.Fatalf("clicking the middle of the bar seeked %v, want about 8:20", fp.seeks)
	}
}

// A signed-in home comes from the TV client, which names a video's author but
// sends no avatar: the cards show first and take their avatars after.
func TestYTHomeCardsTakeAvatarsAfterShowing(t *testing.T) {
	release := make(chan struct{})
	svc := &stubYTService{
		homeFn: func(context.Context, string) (yt.FeedPage, error) {
			return yt.FeedPage{Items: []yt.Video{{ID: "M7lc1UVf-VE", Title: "TV Tile", Author: "URABUS"}}}, nil
		},
		ownersFn: func(items []yt.Video) {
			<-release
			items[0].AuthorAvatar = "https://yt3.ggpht.com/urabus=s88"
			items[0].ChannelID = "UCurabus"
		},
	}
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(t.TempDir(), "settings.json"),
		newYTService: func(yt.Config) yt.Service { return svc },
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })
	a.switchMode(modeYouTube)
	waitYTPost(t, a, tt, func() bool { return len(a.yt.home.items) == 1 })
	if v := a.yt.home.items[0]; v.AuthorAvatar != "" {
		t.Fatalf("avatar before its lookup: %+v", v)
	}
	close(release)
	waitYTPost(t, a, tt, func() bool { return a.yt.home.items[0].AuthorAvatar != "" })
	if v := a.yt.home.items[0]; v.AuthorAvatar != "https://yt3.ggpht.com/urabus=s88" || v.ChannelID != "UCurabus" {
		t.Fatalf("card after the lookup: %+v", v)
	}
}

// YouTube's bot check of a flagged proxy exit offers the web sign-in that
// passes it; other refusals do not.
func TestYTSignInRefusalOffersVerify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ws     yt.WatchSession
		verify bool
	}{
		{"bot check", yt.WatchSession{PlayabilityErr: "请登录，以便我们确认你不是聊天机器人", NeedSignIn: true}, true},
		{"unavailable", yt.WatchSession{PlayabilityErr: "此视频无法播放"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &stubYTService{watchFn: func(_ context.Context, videoID string) (*yt.WatchSession, error) {
				ws := tc.ws
				ws.VideoID = videoID
				return &ws, nil
			}}
			a := withRoots(&app{
				pages:        []*page{stub("推荐", 1)},
				posted:       make(chan func(), 128),
				settingsFile: filepath.Join(t.TempDir(), "settings.json"),
				volume:       1,
				speed:        1,
				newYTService: func(yt.Config) yt.Service { return svc },
			})
			tt := newTester(a)
			t.Cleanup(func() { a.ytClose() })
			a.switchMode(modeYouTube)
			a.ytOpenVideo(yt.Video{ID: "M7lc1UVf-VE"})
			waitYTPost(t, a, tt, func() bool { return a.yt.player.errMsg != "" })
			tt.Frame()
			if got := tt.HasText("登录验证"); got != tc.verify {
				t.Fatalf("登录验证 shown = %v, want %v; texts %q", got, tc.verify, tt.Texts())
			}
		})
	}
}

// A seek that waits for its data shows a spinner until the video plays on;
// a video waiting for its first picture shows none (its cover shows).
func TestYTSeekShowsSpinnerUntilVideoPlaysOn(t *testing.T) {
	var fp *fakeHGVideoPlayer
	svc := &stubYTService{
		watchFn: func(_ context.Context, videoID string) (*yt.WatchSession, error) {
			return &yt.WatchSession{
				VideoID:         videoID,
				ServerABRURL:    "https://rr1.googlevideo.com/videoplayback",
				UstreamerConfig: []byte("cfg"),
				Formats:         []yt.Format{{Itag: 137, MimeType: "video/mp4", Codecs: "avc1.640028", Height: 1080, Width: 1920, FPS: 30, IsVideo: true}},
				Detail:          yt.VideoDetail{Video: yt.Video{ID: videoID, Title: "Seek", DurationSec: 1000}},
			}, nil
		},
	}
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(t.TempDir(), "settings.json"),
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service { return svc },
		prepareYTSABR: func(_ context.Context, _ yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return ws.ServerABRURL, nil, nil
		},
		openYTStream: func(context.Context, string, media.StreamOptions, bool) (players, error) {
			fp = &fakeHGVideoPlayer{dur: 1000 * time.Second, volume: 1, speed: 1}
			return players{vp: fp}, nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })
	a.switchMode(modeYouTube)
	a.ytOpenVideo(yt.Video{ID: "M7lc1UVf-VE"})
	waitYTPost(t, a, tt, func() bool { return a.yt.player.pl.vp != nil })
	spinner := func() bool { _, ok := tt.Find("正在缓冲"); return ok }

	tt.Advance(time.Second)
	if spinner() {
		t.Fatal("a video waiting for its first picture shows the spinner")
	}
	if err := tt.Click("进度"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(100 * time.Millisecond)
	if spinner() {
		t.Fatal("spinner before seekSpinnerAfter: a seek into buffered data would flash it")
	}
	tt.Advance(300 * time.Millisecond)
	if !spinner() {
		t.Fatal("a seek still waiting for data after 400ms shows no spinner")
	}
	fp.mu.Lock()
	fp.pos += 200 * time.Millisecond
	fp.mu.Unlock()
	tt.Advance(150 * time.Millisecond)
	if spinner() {
		t.Fatal("spinner stays after the video plays on")
	}
}

func TestYTWatchStartsStreamBeforeDetailArrives(t *testing.T) {
	releaseDetail := make(chan struct{})
	svc := &stubYTService{
		watchFn: func(_ context.Context, videoID string) (*yt.WatchSession, error) {
			return &yt.WatchSession{
				VideoID:         videoID,
				DetailPending:   true,
				AccountPending:  true,
				ServerABRURL:    "https://rr1.googlevideo.com/videoplayback",
				UstreamerConfig: []byte("cfg"),
				Formats:         []yt.Format{{Itag: 137, MimeType: "video/mp4", Codecs: "avc1.640028", Height: 1080, Width: 1920, FPS: 30, IsVideo: true}},
				Detail:          yt.VideoDetail{Video: yt.Video{ID: videoID, Title: "Fast Start", DurationSec: 120}},
			}, nil
		},
		watchDetailFn: func(context.Context, string, string, bool) (yt.VideoDetail, error) {
			<-releaseDetail
			return yt.VideoDetail{
				SubCountText:  "120万订阅",
				LikesText:     "9.8万",
				Liked:         true,
				Subscribed:    true,
				CommentsToken: "cmt-later",
				Related:       []yt.Video{{ID: "LXb3EKWsInQ", Title: "Related Async"}},
			}, nil
		},
		commentsFn: func(_ context.Context, token string) (yt.CommentPage, error) {
			return yt.CommentPage{TotalText: "5", Items: []yt.Comment{{ID: "c1", Author: "Bob", Text: token}}}, nil
		},
	}
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(t.TempDir(), "settings.json"),
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service { return svc },
		prepareYTSABR: func(_ context.Context, _ yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return ws.ServerABRURL, nil, nil
		},
		openYTStream: func(context.Context, string, media.StreamOptions, bool) (players, error) {
			return players{vp: &fakeHGVideoPlayer{dur: 120 * time.Second, volume: 1, speed: 1}}, nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })
	a.switchMode(modeYouTube)
	a.ytOpenVideo(yt.Video{ID: "M7lc1UVf-VE"})

	// Stream must open and play while WatchDetail is still blocked.
	waitYTPost(t, a, tt, func() bool { return a.yt.player != nil && a.yt.player.pl.vp != nil })
	if len(a.yt.player.detail.Related) != 0 {
		t.Fatal("expected related videos not populated before WatchDetail finishes")
	}

	close(releaseDetail)
	waitYTPost(t, a, tt, func() bool {
		return len(a.yt.player.detail.Related) == 1 && len(a.yt.player.comments.items) == 1
	})
	if d := a.yt.player.detail; !d.Liked || !d.Subscribed || d.SubCountText != "120万订阅" || d.LikesText != "9.8万" {
		t.Fatalf("WatchDetail not merged: %+v", d)
	}
}

func TestYTWebJSCacheSigningSeedAndIdlePolicy(t *testing.T) {
	cacheDir := t.TempDir()
	var fetches int
	svc := &stubYTService{
		fetchTextFn: func(_ context.Context, rawURL string) (string, error) {
			fetches++
			return "/* " + rawURL + " */", nil
		},
	}
	a := &app{cacheDir: cacheDir, mode: modeYouTube}
	w := &ytWeb{a: a}

	// Immutable player and BotGuard scripts hit disk cache on the second fetch.
	u1 := "https://www.youtube.com/s/player/b485e332/player_es6.vflset/zh_CN/base.js"
	got1, err := w.fetchCachedText(context.Background(), svc, u1)
	if err != nil || got1 == "" || fetches != 1 {
		t.Fatalf("first fetch: got=%q err=%v fetches=%d", got1, err, fetches)
	}
	got2, err := w.fetchCachedText(context.Background(), svc, u1)
	if err != nil || got2 != got1 || fetches != 1 {
		t.Fatalf("cached fetch should not hit network: got=%q err=%v fetches=%d", got2, err, fetches)
	}
	if !w.hasCachedText(u1) {
		t.Fatal("expected hasCachedText true after cache write")
	}

	// Signing snapshot persists and seeds a fresh service on startup.
	w.saveSigningSnapshot(u1, 20779)
	w2 := &ytWeb{a: &app{cacheDir: cacheDir}}
	w2.seedSigning(svc)
	if svc.signedJSURL != u1 || svc.signedSTS != 20779 {
		t.Fatalf("seedSigning = (%q, %d), want (%q, 20779)", svc.signedJSURL, svc.signedSTS, u1)
	}

	// Cache prunes old immutable JS files to ytJSCacheMaxFiles.
	for i := range ytJSCacheMaxFiles + 2 {
		u := "https://www.google.com/js/th/hash" + string(rune('a'+i)) + ".js"
		if _, err := w.fetchCachedText(context.Background(), svc, u); err != nil {
			t.Fatalf("fetch %s: %v", u, err)
		}
	}
	entries, err := os.ReadDir(w.jsCacheDir())
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	jsCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".js") {
			jsCount++
		}
	}
	if jsCount > ytJSCacheMaxFiles {
		t.Fatalf("expected at most %d cached JS files, got %d", ytJSCacheMaxFiles, jsCount)
	}

	// Idle timeout stays long inside YouTube mode and drops short when leaving it.
	if got := w.idleTimeout(); got != ytWebIdleInYT {
		t.Fatalf("idleTimeout in YouTube = %v, want %v", got, ytWebIdleInYT)
	}
	a.mode = modeDouyin
	if got := w.idleTimeout(); got != ytWebIdleAway {
		t.Fatalf("idleTimeout away from YouTube = %v, want %v", got, ytWebIdleAway)
	}
}

func TestYTHoverPrefetchDebouncesConsumesOnceAndPreconnects(t *testing.T) {
	var watchCalls int
	var preconnectHits int
	var mu sync.Mutex
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/generate_204" {
			mu.Lock()
			preconnectHits++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer mediaSrv.Close()

	svc := &stubYTService{
		fastReady:   true,
		mediaClient: mediaSrv.Client(),
		homeFn: func(context.Context, string) (yt.FeedPage, error) {
			return yt.FeedPage{Items: []yt.Video{{ID: "M7lc1UVf-VE", Title: "Hover Card"}}}, nil
		},
		watchFn: func(_ context.Context, videoID string) (*yt.WatchSession, error) {
			mu.Lock()
			watchCalls++
			mu.Unlock()
			return &yt.WatchSession{
				VideoID:         videoID,
				ServerABRURL:    mediaSrv.URL + "/videoplayback?n=abc",
				UstreamerConfig: []byte("cfg"),
				Formats:         []yt.Format{{Itag: 137, MimeType: "video/mp4", Codecs: "avc1.640028", Height: 1080, Width: 1920, FPS: 30, IsVideo: true}},
				Detail:          yt.VideoDetail{Video: yt.Video{ID: videoID, Title: "Hover Card", DurationSec: 120}},
			}, nil
		},
	}
	a := withRoots(&app{
		pages:        []*page{stub("推荐", 1)},
		posted:       make(chan func(), 128),
		settingsFile: filepath.Join(t.TempDir(), "settings.json"),
		volume:       1,
		speed:        1,
		newYTService: func(yt.Config) yt.Service { return svc },
		prepareYTSABR: func(_ context.Context, _ yt.Service, ws *yt.WatchSession) (string, []byte, error) {
			return ws.ServerABRURL, nil, nil
		},
		openYTStream: func(context.Context, string, media.StreamOptions, bool) (players, error) {
			return players{vp: &fakeHGVideoPlayer{dur: 120 * time.Second, volume: 1, speed: 1}}, nil
		},
	})
	tt := newTester(a)
	t.Cleanup(func() { a.ytClose() })
	a.switchMode(modeYouTube)
	waitYTPost(t, a, tt, func() bool { return len(a.yt.home.items) == 1 })

	r, ok := tt.Find("Hover Card")
	if !ok {
		t.Fatalf("card not found; texts=%q", tt.Texts())
	}
	// Hover starts debounce; before ytHoverPrefetchDelay no Watch call runs.
	tt.Move(r.X+10, r.Y+10)
	tt.Advance(50 * time.Millisecond)
	mu.Lock()
	early := watchCalls
	mu.Unlock()
	if early != 0 {
		t.Fatalf("watch called before hover debounce: %d", early)
	}

	// Past debounce, Watch prefetches once and warms /generate_204.
	tt.Advance(200 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		gotW, gotP := watchCalls, preconnectHits
		mu.Unlock()
		if gotW == 1 && gotP == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotW, gotP := watchCalls, preconnectHits
	mu.Unlock()
	if gotW != 1 || gotP != 1 {
		t.Fatalf("expected 1 hover prefetch + 1 preconnect, got watch=%d preconnect=%d", gotW, gotP)
	}

	// Clicking the hovered card consumes the cached WatchSession with zero extra Watch call.
	if err := tt.Click("Hover Card"); err != nil {
		t.Fatal(err)
	}
	waitYTPost(t, a, tt, func() bool { return a.yt.player != nil && a.yt.player.pl.vp != nil })
	mu.Lock()
	afterClick := watchCalls
	mu.Unlock()
	if afterClick != 1 {
		t.Fatalf("click should reuse prefetched WatchSession, got %d Watch calls", afterClick)
	}
}
