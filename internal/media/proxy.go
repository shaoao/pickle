package media

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpproxy"
)

const (
	maxPlaylistBytes = 4 << 20
	vodHeadCacheSize = 256 << 10 // 256 KiB preflight head cache for instant VOD startup
)

var m3u8URIAttr = regexp.MustCompile(`URI="([^"]+)"`)

// StreamOptions configures custom HTTP headers and optional ISO-BMFF CENC
// (AES-128-CTR) streaming decryption for a media stream. Client, when set,
// fetches the stream instead of the loopback proxy's own (which follows the
// environment's proxy), as TikTok's goes through its proxy and nothing else
// does; a stream with one always goes through the loopback proxy.
type StreamOptions struct {
	Headers    map[string]string
	DecryptKey []byte // optional 16-byte AES-128-CTR (cenc) key
	Client     *http.Client
	DASH       *DASHSource // optional split-track DASH stream bridged to HLS
	SABR       *SABRSource // optional YouTube SABR stream bridged to HLS
	FilterAds  bool        // strip short inserted HLS ad bursts on VOD playlists

	// Loudness is what the service says of the stream's loudness; with
	// LoudnessNorm the player levels the stream toward LoudnessTargetLUFS.
	Loudness     LoudnessMeta
	LoudnessNorm bool

	// onSegmentAudio receives, now and then, the head of an HLS segment the
	// proxy served (kind "ts" or "adts"), on a goroutine of its own, for the
	// macOS player to measure loudness AVPlayer gives no access to.
	onSegmentAudio func(data []byte, kind string)
}

const (
	segmentAudioEvery = 2 * time.Second
	segmentAudioMax   = 192 << 10
)

type proxyRoute struct {
	addr      string // host:port the route's player reaches the proxy at
	source    string
	headers   map[string]string
	client    *http.Client // fetches source upstream
	filterAds bool
	isLAN     bool
	plan      *cencPlan
	dash      *dashPlan
	sabr      *sabrPlan
	mkvPlan   *mkvPlan
	ctx       context.Context
	cancel    context.CancelFunc

	segmentAudio   func(data []byte, kind string)
	segmentAudioAt atomic.Int64 // UnixNano of the last segment handed to segmentAudio

	// Optional one-shot cached playlist from preflight probe so the first
	// Media Foundation request does not fetch the .m3u8 a second time.
	mu         sync.Mutex
	hevcRemux  *tsFMP4Plan
	cachedBody []byte
	cachedType string
	cachedAt   time.Time

	// Optional cached head bytes from VOD preflight so HEAD and initial Range
	// reads respond immediately from RAM instead of paying another network RTT.
	headData   []byte
	headTotal  int64
	headType   string
	headETag   string
	headMod    string
	headRanges bool
}

type streamProxy struct {
	listen string // listen address; "" is loopback only
	once   sync.Once
	addr   string
	err    error
	client *http.Client

	mu     sync.RWMutex
	routes map[string]*proxyRoute
}

var localProxy = &streamProxy{
	routes: make(map[string]*proxyRoute),
	client: &http.Client{
		Transport: &http.Transport{
			Proxy: func(r *http.Request) (*url.URL, error) {
				return httpproxy.FromEnvironment().ProxyFunc()(r.URL)
			},
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: 20 * time.Second,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
		},
	},
}

// lanProxy serves streams to LAN players (DLNA renderers). It keeps routes
// of its own, so a loopback route never becomes reachable from the network.
var lanProxy = &streamProxy{
	listen: ":0",
	routes: make(map[string]*proxyRoute),
	client: localProxy.client,
}

// upstreamIdle is how long a read of a stream's body waits for its next
// bytes. A connection that goes quiet without closing would hold the
// player's read for good: Media Foundation then neither plays on nor
// reports buffering, and its seeks wait behind that read. Past it the
// request fails, the player sees its connection close, and asks again from
// where it got to.
var upstreamIdle = 15 * time.Second

var errUpstreamIdle = errors.New("media: the stream stopped sending")

// fetch sends req through client; a read of the response's body fails
// once it waited upstreamIdle for bytes.
func fetch(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	b := &idleBody{body: resp.Body, cancel: cancel}
	b.timer = time.AfterFunc(upstreamIdle, b.expire)
	b.timer.Stop()
	resp.Body = b
	return resp, nil
}

type idleBody struct {
	body    io.ReadCloser
	cancel  context.CancelFunc
	timer   *time.Timer
	expired atomic.Bool
}

func (b *idleBody) expire() {
	b.expired.Store(true)
	b.cancel()
}

// Read times only its wait for the stream, not the time between reads,
// which is the player's: Media Foundation stops reading while its buffer is
// full.
func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(upstreamIdle)
	n, err := b.body.Read(p)
	b.timer.Stop()
	if err != nil && b.expired.Load() {
		err = errUpstreamIdle
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	err := b.body.Close()
	b.cancel()
	return err
}

func validateHTTPHeaders(headers map[string]string) (map[string]string, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if k == "" || strings.ContainsAny(k, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return nil, errors.New("media: invalid HTTP header")
		}
		out[k] = v
	}
	return out, nil
}

func normalizeLocalSource(source string) (string, bool, error) {
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		return source, false, nil
	}
	if strings.HasPrefix(source, "file://") {
		raw := strings.ReplaceAll(strings.TrimPrefix(source, "file://"), `\`, "/")
		if len(raw) >= 2 && raw[1] == ':' {
			return filepath.FromSlash(raw), true, nil
		}
		u, err := url.Parse("file://" + raw)
		if err != nil {
			return "", false, err
		}
		p := u.Path
		if runtime.GOOS == "windows" {
			p = strings.TrimPrefix(p, "/")
		}
		if u.Host != "" {
			p = "//" + u.Host + u.Path
		}
		return filepath.FromSlash(p), true, nil
	}
	return source, true, nil
}

func (p *streamProxy) ensureStarted() error {
	p.once.Do(func() {
		listen := p.listen
		if listen == "" {
			listen = "127.0.0.1:0"
		}
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			p.err = err
			return
		}
		p.addr = ln.Addr().String()
		srv := &http.Server{Handler: p}
		go func() { _ = srv.Serve(ln) }()
	})
	return p.err
}

func newRouteToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func urlExt(rawURL, fallback string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fallback
	}
	ext := strings.ToLower(path.Ext(u.Path))
	switch ext {
	case ".mp4", ".m4v", ".mov", ".m3u8", ".mpd", ".ts", ".m4s", ".aac", ".mp3", ".webm", ".mkv", ".key":
		return ext
	default:
		return fallback
	}
}

func isPlaylistResponse(rawURL, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "x-mpegurl") {
		return true
	}
	return urlExt(rawURL, "") == ".m3u8"
}

func isDASHManifestResponse(rawURL, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "dash+xml") {
		return true
	}
	return urlExt(rawURL, "") == ".mpd"
}

func isNonMediaTextHead(contentType string, head []byte) bool {
	if len(head) == 0 {
		return false
	}
	ct := strings.ToLower(contentType)
	if !strings.Contains(ct, "text/plain") && !strings.Contains(ct, "text/html") {
		return false
	}
	s := strings.TrimSpace(string(head[:min(256, len(head))]))
	lower := strings.ToLower(s)
	return strings.HasPrefix(s, "@Headers=") ||
		strings.HasPrefix(lower, "<!doctype html") ||
		strings.HasPrefix(lower, "<html")
}

// singleLineHTTPURL returns s when a spider proxy answers a playlist request
// with a single plain-text http(s) URL instead of a 302 redirect.
func singleLineHTTPURL(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return s
}

// ExposeProxy exposes an HTTP(S) media stream through the local loopback proxy
// so external players (IINA, mpv, PotPlayer, VLC) can play header-protected
// streams without needing player-specific header CLI flags. Call release when
// the route is no longer needed.
func ExposeProxy(ctx context.Context, source string, opts StreamOptions, vod bool) (string, func(), error) {
	return localProxy.registerOptions(ctx, source, opts, vod)
}

// ExposeLANProxy works like ExposeProxy but binds a LAN-reachable listener and
// rewrites playlist URLs using the local IP facing targetHost so LAN DLNA
// renderers can fetch the stream.
func ExposeLANProxy(ctx context.Context, source string, opts StreamOptions, vod bool, targetHost string) (string, func(), error) {
	ip, err := lanIPFor(targetHost)
	if err != nil {
		return "", nil, err
	}
	return lanProxy.registerAt(ctx, ip, source, opts, vod)
}

// lanIPFor returns this machine's IPv4 address on the route to targetHost (a
// host or host:port; "" means the SSDP multicast group). Dialing UDP sends
// nothing, it only picks the route.
func lanIPFor(targetHost string) (string, error) {
	host := strings.TrimSpace(targetHost)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		host = "239.255.255.250"
	}
	conn, err := net.Dial("udp", net.JoinHostPort(host, "1900"))
	if err != nil {
		return "", fmt.Errorf("media: no route to %s: %w", host, err)
	}
	defer conn.Close()
	ip := conn.LocalAddr().(*net.UDPAddr).IP.To4()
	if ip == nil {
		return "", fmt.Errorf("media: no IPv4 address on the route to %s", host)
	}
	return ip.String(), nil
}

// register exposes an HTTP(S) media stream through a loopback URL that injects
// the required headers and rewrites HLS playlists without touching disk.
// A lightweight preflight check validates reachability and fails fast on 4xx/5xx.
func (p *streamProxy) register(ctx context.Context, source string, headers map[string]string, vod bool) (string, func(), error) {
	return p.registerOptions(ctx, source, StreamOptions{Headers: headers}, vod)
}

func (p *streamProxy) registerOptions(ctx context.Context, source string, opts StreamOptions, vod bool) (string, func(), error) {
	return p.registerAt(ctx, "", source, opts, vod)
}

// registerAt registers a route whose URLs, its playlists' included, name the
// proxy as host (an IP the player reaches it at) instead of its listen
// address; "" keeps the listen address.
func (p *streamProxy) registerAt(ctx context.Context, host, source string, opts StreamOptions, vod bool) (string, func(), error) {
	if len(opts.DecryptKey) != 0 && len(opts.DecryptKey) != 16 {
		return "", nil, errors.New("media: decrypt key must be 16 bytes")
	}
	hdrs, err := validateHTTPHeaders(opts.Headers)
	if err != nil {
		return "", nil, err
	}
	if opts.DASH == nil && opts.SABR == nil {
		u, err := url.Parse(source)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", nil, errors.New("media: unsupported stream URL")
		}
	}
	if err := p.ensureStarted(); err != nil {
		return "", nil, err
	}
	addr := p.addr
	if host != "" {
		_, port, _ := net.SplitHostPort(p.addr)
		addr = net.JoinHostPort(host, port)
	}
	token, err := newRouteToken()
	if err != nil {
		return "", nil, err
	}

	client := p.client
	if opts.Client != nil {
		client = opts.Client
	}
	routeCtx, routeCancel := context.WithCancel(context.Background())
	route := &proxyRoute{
		addr:      addr,
		source:    source,
		headers:   hdrs,
		client:    client,
		filterAds: opts.FilterAds && vod,
		isLAN:     host != "",
		ctx:       routeCtx,
		cancel:    routeCancel,

		segmentAudio: opts.onSegmentAudio,
	}

	if opts.DASH != nil {
		probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
		defer probeCancel()
		dp, derr := newDASHPlan(probeCtx, client, opts.DASH, hdrs)
		if derr != nil {
			routeCancel()
			return "", nil, derr
		}
		route.dash = dp
		p.mu.Lock()
		p.routes[token] = route
		p.mu.Unlock()

		var once sync.Once
		release := func() {
			once.Do(func() {
				p.mu.Lock()
				delete(p.routes, token)
				p.mu.Unlock()
				routeCancel()
			})
		}
		return fmt.Sprintf("http://%s/s/%s/stream.m3u8", addr, token), release, nil
	}

	if opts.SABR != nil {
		// No deadline over the whole: before a video starts YouTube may hold it
		// back as long as the ad it would have shown, 24 s and more (measured
		// 2026-11-30), and each request has its own timeouts.
		sp, serr := newSABRPlan(ctx, routeCtx, client, opts.SABR, hdrs)
		if serr != nil {
			routeCancel()
			return "", nil, serr
		}
		route.sabr = sp
		if opts.SABR.Live {
			go sp.followLive(routeCtx)
		}
		p.mu.Lock()
		p.routes[token] = route
		p.mu.Unlock()

		var once sync.Once
		release := func() {
			once.Do(func() {
				p.mu.Lock()
				delete(p.routes, token)
				p.mu.Unlock()
				routeCancel()
			})
		}
		return fmt.Sprintf("http://%s/s/%s/stream.m3u8", addr, token), release, nil
	}

	fallbackExt := ".mp4"
	if !vod {
		fallbackExt = ".m3u8"
	}
	ext := urlExt(source, fallbackExt)

	if len(opts.DecryptKey) == 16 {
		keyCopy := append([]byte(nil), opts.DecryptKey...)
		probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
		defer probeCancel()
		plan, perr := newCENCPlan(probeCtx, client, source, hdrs, keyCopy)
		if perr != nil {
			routeCancel()
			return "", nil, perr
		}
		route.plan = plan
		if ext == ".m3u8" || ext == "" {
			ext = ".mp4"
		}
	} else {
		// Preflight check: verify the stream is reachable before starting the native
		// player, and cache the initial HLS playlist so the player's first GET is free.
		probeCtx, probeCancel := context.WithTimeout(ctx, 8*time.Second)
		defer probeCancel()
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, source, nil)
		if err != nil {
			routeCancel()
			return "", nil, err
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		wantManifest := ext == ".m3u8" || ext == ".mpd"
		if !wantManifest {
			if vod {
				req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", vodHeadCacheSize-1))
			} else {
				req.Header.Set("Range", "bytes=0-0")
			}
		}
		resp, err := fetch(client, req)
		if err != nil {
			routeCancel()
			return "", nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			routeCancel()
			return "", nil, fmt.Errorf("media: HTTP %d", resp.StatusCode)
		}
		ct := resp.Header.Get("Content-Type")
		if isDASHManifestResponse(resp.Request.URL.String(), ct) {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
			resp.Body.Close()
			if rerr != nil {
				routeCancel()
				return "", nil, rerr
			}
			if len(body) > maxPlaylistBytes {
				routeCancel()
				return "", nil, errors.New("media: DASH manifest too large")
			}
			dashSrc, perr := parseMPD(body, resp.Request.URL)
			if perr != nil {
				routeCancel()
				return "", nil, perr
			}
			dashCtx, dashCancel := context.WithTimeout(ctx, 15*time.Second)
			dp, derr := newDASHPlan(dashCtx, client, dashSrc, hdrs)
			dashCancel()
			if derr != nil {
				routeCancel()
				return "", nil, derr
			}
			route.dash = dp
			ext = ".m3u8"
		} else if isPlaylistResponse(resp.Request.URL.String(), ct) {
			ext = ".m3u8"
			playlistURL := resp.Request.URL
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
			resp.Body.Close()
			if rerr != nil {
				routeCancel()
				return "", nil, rerr
			}
			if len(body) > maxPlaylistBytes {
				routeCancel()
				return "", nil, errors.New("media: playlist too large")
			}
			trimmed := strings.TrimSpace(string(body))
			if !strings.HasPrefix(trimmed, "#EXTM3U") {
				if nextURL := singleLineHTTPURL(trimmed); nextURL != "" {
					req2, err2 := http.NewRequestWithContext(probeCtx, http.MethodGet, nextURL, nil)
					if err2 == nil {
						for k, v := range hdrs {
							req2.Header.Set(k, v)
						}
						if resp2, err2 := fetch(client, req2); err2 == nil {
							if resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
								if body2, rerr2 := io.ReadAll(io.LimitReader(resp2.Body, maxPlaylistBytes+1)); rerr2 == nil && len(body2) <= maxPlaylistBytes {
									body = body2
									trimmed = strings.TrimSpace(string(body2))
									playlistURL = resp2.Request.URL
									route.source = resp2.Request.URL.String()
								}
							}
							resp2.Body.Close()
						}
					}
				}
			}
			if !strings.HasPrefix(trimmed, "#EXTM3U") {
				routeCancel()
				return "", nil, errors.New("media: invalid HLS playlist")
			}
			playlistText := string(body)
			if route.filterAds {
				playlistText, _ = filterM3U8Ads(playlistText)
			}
			rewritten := route.rewritePlaylist(probeCtx, playlistText, playlistURL, addr, token)
			route.cachedBody = []byte(rewritten)
			route.cachedType = "application/vnd.apple.mpegurl"
			route.cachedAt = time.Now()
		} else if vod && !wantManifest {
			if resp.StatusCode == http.StatusPartialContent {
				total, hasTotal := parseContentRangeTotal(resp.Header.Get("Content-Range"))
				head, rerr := io.ReadAll(io.LimitReader(resp.Body, vodHeadCacheSize))
				resp.Body.Close()
				if rerr == nil && len(head) > 0 && hasTotal && total > 0 {
					route.headData = head
					route.headTotal = total
					route.headType = ct
					route.headETag = resp.Header.Get("ETag")
					route.headMod = resp.Header.Get("Last-Modified")
					route.headRanges = true
					// Follow any redirect target so subsequent tail reads hit the final CDN node directly.
					if finalURL := resp.Request.URL.String(); finalURL != "" {
						route.source = finalURL
					}
				}
			} else if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 && resp.ContentLength <= vodHeadCacheSize {
				head, rerr := io.ReadAll(io.LimitReader(resp.Body, vodHeadCacheSize))
				resp.Body.Close()
				if rerr == nil && int64(len(head)) == resp.ContentLength {
					route.headData = head
					route.headTotal = resp.ContentLength
					route.headType = ct
					route.headETag = resp.Header.Get("ETag")
					route.headMod = resp.Header.Get("Last-Modified")
					route.headRanges = strings.EqualFold(resp.Header.Get("Accept-Ranges"), "bytes")
				}
			} else {
				resp.Body.Close()
			}
			if isNonMediaTextHead(route.headType, route.headData) {
				routeCancel()
				return "", nil, errors.New("media: upstream returned non-media text instead of video")
			}
			if !route.isLAN && isMKVHeader(route.headData) {
				if plan, merr := newMKVPlan(probeCtx, client, route.source, hdrs, route.headData, route.headTotal); merr == nil && plan != nil {
					route.mkvPlan = plan
					route.headData = nil
					route.headTotal = 0
					ext = ".m3u8"
					route.cachedBody = []byte(plan.playlist(addr, token))
					route.cachedType = "application/vnd.apple.mpegurl"
					route.cachedAt = time.Now()
				}
			}
			if route.mkvPlan == nil && runtime.GOOS == "darwin" && len(route.headData) > 0 {
				patchHEV1InPlace(route.headData)
			}
		} else {
			resp.Body.Close()
		}
	}

	p.mu.Lock()
	p.routes[token] = route
	p.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.routes, token)
			p.mu.Unlock()
			routeCancel()
		})
	}
	return fmt.Sprintf("http://%s/s/%s/stream%s", addr, token, ext), release, nil
}

func (p *streamProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Expected path: /s/<token>/<file>
	trimmed := strings.TrimPrefix(r.URL.Path, "/s/")
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 || trimmed == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	token := trimmed[:slash]
	leaf := trimmed[slash+1:]

	p.mu.RLock()
	route := p.routes[token]
	p.mu.RUnlock()
	if route == nil {
		http.NotFound(w, r)
		return
	}
	if route.dash != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.dash.serve(reqCtx, w, r, leaf)
		return
	}
	if route.sabr != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.sabr.serve(reqCtx, w, r, leaf)
		return
	}
	if route.mkvPlan != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.mkvPlan.serve(reqCtx, w, r, route.addr, token, leaf)
		return
	}

	if leaf == "init.mp4" {
		route.mu.Lock()
		hevc := route.hevcRemux
		route.mu.Unlock()
		if hevc == nil || len(hevc.initMP4) == 0 {
			http.NotFound(w, r)
			return
		}
		serveBytesWithRange(w, r, "video/mp4", hevc.initMP4)
		return
	}

	var remuxPlan *tsFMP4Plan
	if leaf == "seg.m4s" {
		route.mu.Lock()
		remuxPlan = route.hevcRemux
		route.mu.Unlock()
	}

	var target string
	isRoot := strings.HasPrefix(leaf, "stream")
	if isRoot {
		if route.plan != nil {
			reqCtx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(route.ctx, cancel)
			defer stop()
			route.plan.serve(reqCtx, w, r)
			return
		}
		if len(route.headData) > 0 && route.headTotal > 0 {
			if p.serveCachedHead(w, r, route) {
				return
			}
		}
		target = route.source
		if r.Method == http.MethodGet {
			route.mu.Lock()
			body, ct, at := route.cachedBody, route.cachedType, route.cachedAt
			route.cachedBody = nil
			route.mu.Unlock()
			if len(body) > 0 && time.Since(at) < 5*time.Second {
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body)
				return
			}
		}
	} else {
		enc := r.URL.Query().Get("u")
		raw, err := base64.RawURLEncoding.DecodeString(enc)
		if err != nil {
			http.Error(w, "bad target", http.StatusBadRequest)
			return
		}
		target = string(raw)
	}

	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, "forbidden scheme", http.StatusForbidden)
		return
	}

	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(route.ctx, cancel)
	defer stop()

	if remuxPlan != nil {
		// Fetch the full upstream MPEG-TS segment and remux into fMP4 (moof+mdat).
		upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		for k, v := range route.headers {
			upReq.Header.Set(k, v)
		}
		resp, err := fetch(route.client, upReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			http.Error(w, fmt.Sprintf("upstream HTTP %d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		tsBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxTSSegmentSize+1))
		if err != nil || len(tsBytes) > maxTSSegmentSize {
			http.Error(w, "segment read failed", http.StatusBadGateway)
			return
		}
		seqIdx, _ := strconv.Atoi(r.URL.Query().Get("seq"))
		if seqIdx < 0 {
			seqIdx = 0
		}
		route.sampleSegmentAudio(tsBytes, "ts")
		fmp4, err := remuxTSToFMP4(tsBytes, uint32(seqIdx+1), remuxPlan)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		serveBytesWithRange(w, r, "video/iso.segment", fmp4)
		return
	}

	method := r.Method
	if method != http.MethodHead {
		method = http.MethodGet
	}
	upReq, err := http.NewRequestWithContext(reqCtx, method, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	for k, v := range route.headers {
		upReq.Header.Set(k, v)
	}
	for _, h := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
		if v := r.Header.Get(h); v != "" {
			upReq.Header.Set(h, v)
		}
	}

	resp, err := fetch(route.client, upReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	body := io.Reader(resp.Body)
	if method == http.MethodGet && leaf == "seg.ts" && wholeResponse(resp) {
		br := bufio.NewReaderSize(resp.Body, tsDisguisePeek)
		head, _ := br.Peek(tsDisguisePeek)
		// Cloudflare in front of such a CDN at times gzips the segment
		// even for a Range request that did not ask for it (2026-12-01).
		gz := bytes.HasPrefix(head, []byte{0x1f, 0x8b, 0x08})
		if off := tsStart(head); gz || off > 0 || (off == 0 && strings.HasPrefix(strings.ToLower(ct), "image/")) {
			// MPEG-TS behind a fake image header: the player would take it
			// for a picture. Serve the bare TS, sized, for the player's own
			// Range (Media Foundation asks for "bytes=0-").
			data, err := io.ReadAll(io.LimitReader(br, maxTSSegmentSize+1))
			if err == nil && gz {
				var zr *gzip.Reader
				if zr, err = gzip.NewReader(bytes.NewReader(data)); err == nil {
					data, err = io.ReadAll(io.LimitReader(zr, maxTSSegmentSize+1))
					off = tsStart(data[:min(len(data), tsDisguisePeek)])
				}
			}
			if err != nil || len(data) > maxTSSegmentSize {
				http.Error(w, "segment read failed", http.StatusBadGateway)
				return
			}
			if off < 0 {
				serveBytesWithRange(w, r, ct, data)
				return
			}
			route.sampleSegmentAudio(data[off:], "ts")
			serveBytesWithRange(w, r, "video/mp2t", data[off:])
			return
		}
		body = br
	}
	if kind := segmentAudioKind(leaf); kind != "" && method == http.MethodGet && wholeResponse(resp) && route.claimSegmentAudio() {
		body = &segmentTee{r: body, buf: make([]byte, 0, segmentAudioMax), kind: kind, done: route.segmentAudio}
	}
	if method == http.MethodGet && resp.StatusCode >= 200 && resp.StatusCode < 300 && isPlaylistResponse(resp.Request.URL.String(), ct) {
		body, rerr := io.ReadAll(io.LimitReader(body, maxPlaylistBytes+1))
		if rerr != nil || len(body) > maxPlaylistBytes {
			http.Error(w, "playlist read failed", http.StatusBadGateway)
			return
		}
		playlistText := string(body)
		if route.filterAds {
			playlistText, _ = filterM3U8Ads(playlistText)
		}
		rewritten := route.rewritePlaylist(reqCtx, playlistText, resp.Request.URL, route.addr, token)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rewritten)
		return
	}

	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	if method == http.MethodGet {
		if runtime.GOOS == "darwin" && isMP4Content(r.URL.Path, ct) {
			pw := &hev1PatchWriter{dst: w}
			_, _ = io.Copy(pw, body)
			_ = pw.Flush()
			return
		}
		_, _ = io.Copy(w, body)
	}
}

func segmentAudioKind(leaf string) string {
	switch leaf {
	case "seg.ts":
		return "ts"
	case "seg.aac":
		return "adts"
	}
	return ""
}

// claimSegmentAudio reports whether a segment served now should go to
// segmentAudio: at most one every segmentAudioEvery.
func (route *proxyRoute) claimSegmentAudio() bool {
	if route.segmentAudio == nil {
		return false
	}
	now := time.Now().UnixNano()
	last := route.segmentAudioAt.Load()
	return now-last >= int64(segmentAudioEvery) && route.segmentAudioAt.CompareAndSwap(last, now)
}

// sampleSegmentAudio hands a copy of data's head to segmentAudio when one
// is due, without waiting for it.
func (route *proxyRoute) sampleSegmentAudio(data []byte, kind string) {
	if route.claimSegmentAudio() {
		go route.segmentAudio(append([]byte(nil), data[:min(len(data), segmentAudioMax)]...), kind)
	}
}

// segmentTee copies the first cap(buf) bytes read through it and hands them
// to done, on a goroutine of its own, once it has them or the body ends.
type segmentTee struct {
	r    io.Reader
	buf  []byte
	kind string
	done func([]byte, string)
}

func (t *segmentTee) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if t.buf != nil {
		t.buf = append(t.buf, p[:min(n, cap(t.buf)-len(t.buf))]...)
		if len(t.buf) == cap(t.buf) || err != nil {
			go t.done(t.buf, t.kind)
			t.buf = nil
		}
	}
	return n, err
}

// tsDisguisePeek is how far into an HLS segment a fake image header may run.
const tsDisguisePeek = 64 << 10

// wholeResponse reports that resp carries the whole file: a 200, or a 206
// whose range runs from its first byte to its last.
func wholeResponse(resp *http.Response) bool {
	if resp.StatusCode == http.StatusOK {
		return true
	}
	if resp.StatusCode != http.StatusPartialContent {
		return false
	}
	var first, last, total int64
	n, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &first, &last, &total)
	return n == 3 && first == 0 && last == total-1
}

// tsStart finds where MPEG-TS begins in a segment some sites disguise as a
// JPEG or PNG by prepending an image: three packets in a row must start
// with the sync byte. It returns -1 when the data is not TS.
func tsStart(data []byte) int {
	for i := 0; i+2*tsPacketSize < len(data); i++ {
		if data[i] == 0x47 && data[i+tsPacketSize] == 0x47 && data[i+2*tsPacketSize] == 0x47 {
			return i
		}
	}
	return -1
}

func isMP4Content(urlPath, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "mp4") || strings.Contains(ct, "quicktime") || ct == "" || ct == "application/octet-stream" {
		return true
	}
	ext := strings.ToLower(path.Ext(urlPath))
	return ext == ".mp4" || ext == ".m4v" || ext == ".mov"
}

// patchHEV1InPlace rewrites MP4 stsd sample-entry FourCC "hev1" -> "hvc1" in
// place so macOS AVFoundation hardware-decodes FFmpeg-encoded HEVC MP4 files.
func patchHEV1InPlace(buf []byte) {
	// Pattern: "stsd" (4) + version/flags (4) + entry_count (4) + entry_size (4) + "hev1" (4) = 20 bytes.
	for i := 0; i+20 <= len(buf); i++ {
		if buf[i] == 's' && buf[i+1] == 't' && buf[i+2] == 's' && buf[i+3] == 'd' &&
			buf[i+4] == 0 && buf[i+5] == 0 && buf[i+6] == 0 && buf[i+7] == 0 &&
			buf[i+16] == 'h' && buf[i+17] == 'e' && buf[i+18] == 'v' && buf[i+19] == '1' {
			buf[i+17] = 'v'
			buf[i+18] = 'c'
		}
	}
}

// hev1PatchWriter streams bytes to dst while patching "stsd...hev1" -> "hvc1"
// across arbitrary write chunk boundaries with a 19-byte overlap tail.
type hev1PatchWriter struct {
	dst  io.Writer
	tail []byte
}

func (p *hev1PatchWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	buf := make([]byte, len(p.tail)+len(b))
	copy(buf, p.tail)
	copy(buf[len(p.tail):], b)
	patchHEV1InPlace(buf)
	const keep = 19
	if len(buf) <= keep {
		p.tail = buf
		return len(b), nil
	}
	emit := len(buf) - keep
	if _, err := p.dst.Write(buf[:emit]); err != nil {
		return 0, err
	}
	p.tail = append(p.tail[:0], buf[emit:]...)
	return len(b), nil
}

func (p *hev1PatchWriter) Flush() error {
	if len(p.tail) == 0 {
		return nil
	}
	_, err := p.dst.Write(p.tail)
	p.tail = nil
	return err
}

// serveCachedHead serves HEAD and initial Range/GET requests directly from the
// preflight head buffer in RAM, seamlessly streaming any uncached tail from
// upstream when a request starts inside the buffer and extends beyond it.
func (p *streamProxy) serveCachedHead(w http.ResponseWriter, r *http.Request, route *proxyRoute) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	// Let conditional requests pass through to upstream.
	if r.Header.Get("If-Range") != "" || r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
		return false
	}
	total := route.headTotal
	headLen := int64(len(route.headData))
	start, end, partial, ok := parseSingleByteRange(r.Header.Get("Range"), total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return true
	}
	writeMeta := func(reqLen int64) {
		if route.headType != "" {
			w.Header().Set("Content-Type", route.headType)
		}
		if route.headRanges {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		if route.headETag != "" {
			w.Header().Set("ETag", route.headETag)
		}
		if route.headMod != "" {
			w.Header().Set("Last-Modified", route.headMod)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(reqLen, 10))
		w.Header().Set("Cache-Control", "no-store")
		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}
	if r.Method == http.MethodHead {
		writeMeta(end - start + 1)
		return true
	}
	if start >= headLen {
		return false
	}
	reqLen := end - start + 1
	if end < headLen {
		writeMeta(reqLen)
		_, _ = w.Write(route.headData[start : end+1])
		return true
	}
	if !route.headRanges {
		return false
	}
	// Stream cached head bytes immediately (0 ms TTFB), then fetch only the tail.
	writeMeta(reqLen)
	if _, err := w.Write(route.headData[start:headLen]); err != nil {
		return true
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(route.ctx, cancel)
	defer stop()

	upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, route.source, nil)
	if err != nil {
		return true
	}
	for k, v := range route.headers {
		upReq.Header.Set(k, v)
	}
	upReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", headLen, end))
	resp, err := fetch(route.client, upReq)
	if err != nil {
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPartialContent {
		_, _ = io.CopyN(w, resp.Body, end-headLen+1)
	} else if resp.StatusCode == http.StatusOK {
		if _, err := io.CopyN(io.Discard, resp.Body, headLen); err == nil {
			_, _ = io.CopyN(w, resp.Body, end-headLen+1)
		}
	}
	return true
}

func rewriteM3U8(body string, base *url.URL, proxyAddr, token string) string {
	rewriteURL := func(raw string) string {
		ref, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return raw
		}
		abs := base.ResolveReference(ref)
		if abs.Scheme != "http" && abs.Scheme != "https" {
			return raw
		}
		ext := urlExt(abs.String(), ".ts")
		enc := base64.RawURLEncoding.EncodeToString([]byte(abs.String()))
		return fmt.Sprintf("http://%s/s/%s/seg%s?u=%s", proxyAddr, token, ext, enc)
	}

	var out strings.Builder
	out.Grow(len(body) + 256)
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			out.WriteByte('\n')
		case strings.HasPrefix(trimmed, "#"):
			if strings.Contains(line, `URI="`) {
				line = m3u8URIAttr.ReplaceAllStringFunc(line, func(m string) string {
					inner := m[5 : len(m)-1]
					return `URI="` + rewriteURL(inner) + `"`
				})
			}
			out.WriteString(line)
			out.WriteByte('\n')
		default:
			out.WriteString(rewriteURL(trimmed))
			out.WriteByte('\n')
		}
	}
	return out.String()
}
