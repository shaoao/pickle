package hg

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/beilunyang/openhongguo/adapters/memstore"
	"github.com/beilunyang/openhongguo/sdk"
)

// playbackCall is one playback request the test server saw: the content
// type key of a V5 request, or the video_id_type of a legacy one.
type playbackCall struct {
	Key    string
	IDType int
	Cookie string
	Token  string
}

func (p playbackCall) fallback() bool { return (p.Key != "" && p.Key != "1004") || p.IDType == 1 }

// newPlaybackTestClient serves the SDK and the fallback from one server.
// answer returns the body for a playback call; an empty body means 101000.
// An empty profileDir keeps the device in memory.
func newPlaybackTestClient(t *testing.T, profileDir string, answer func(playbackCall) string) (*Client, func() []playbackCall) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []playbackCall
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("gzip body: %v", err)
				return
			}
			body = zr
		}
		raw, _ := io.ReadAll(body)
		var req struct {
			Mixed    map[string][]string `json:"mixed_video_id_map"`
			BizParam struct {
				IDType int `json:"video_id_type"`
			} `json:"biz_param"`
		}
		_ = json.Unmarshal(raw, &req)
		call := playbackCall{Cookie: r.Header.Get("Cookie"), Token: r.Header.Get("x-tt-token")}
		switch {
		case strings.Contains(r.URL.Path, "device_register"):
			http.SetCookie(w, &http.Cookie{Name: "ttreq", Value: "ticket-ok"})
			_, _ = w.Write([]byte(`{"device_id":7100000000000001,"install_id":7200000000000001,"device_id_str":"7100000000000001","install_id_str":"7200000000000001"}`))
			return
		case strings.Contains(r.URL.Path, "video_detail"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"video_data":{"series_id_str":"7100000000000501","series_title":"漫剧解说","episode_cnt":1,"content_type":1001,"video_list":[{"vid":"7100000000000501","title":"解说","vid_index":1,"content_type":1001}]}}}`))
			return
		case strings.HasSuffix(r.URL.Path, pathPlaybackV5):
			for k := range req.Mixed {
				call.Key = k
			}
		case strings.HasSuffix(r.URL.Path, pathPlaybackLegacy):
			call.IDType = req.BizParam.IDType
		default:
			// The SDK registers its guest device with a search read.
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
			return
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		out := answer(call)
		if out == "" {
			out = `{"code":101000,"message":"content_gone"}`
		}
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{ProfileDir: profileDir, Direct: true})
	if err != nil {
		t.Fatal(err)
	}
	var store sdk.ProfileStore = memstore.New()
	if profileDir != "" {
		store = newProfileStore(filepath.Join(profileDir, defaultProfileFile))
	}
	c.profiles = store
	c.fallbackBase = srv.URL
	c.sdk, err = sdk.NewClient(sdk.Options{
		Transport:      newDirectTransport(),
		ProfileStore:   store,
		APIOrigin:      srv.URL,
		RegisterOrigin: srv.URL,
		DeviceResets:   sdk.Int(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, func() []playbackCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]playbackCall(nil), calls...)
	}
}

// sealURL wraps a URL in the 0xa8 key_seed envelope the decoder opens.
func sealURL(t *testing.T, seed, plain string) string {
	t.Helper()
	seedBytes, err := decodeURLBase64(seed)
	if err != nil {
		t.Fatal(err)
	}
	first := sha512.Sum512(seedBytes)
	key := sha512.Sum512(append(first[:], urlSeedConstants...))
	block, err := aes.NewCipher(key[:16])
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := append([]byte(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, key[16:32]).CryptBlocks(buf, buf)
	return base64.StdEncoding.EncodeToString(append([]byte{0xa8, 0, 1, 0}, buf...))
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	pugcEpisode = "7100000000000501"
	// spadeFixture derives spadeFixtureKey (openhongguo's DRM test vector).
	spadeFixture    = "nLwSxG6JI85zhT//c7AK4HauO+lzrg7TdZwO0XWrP+J0pDypqQ=="
	spadeFixtureKey = "1be760855c48a8c86000eeb8c5bb1010"
)

// pugcV5Answer is a V5 answer keyed by episode, its video_list an object
// whose addresses are plain, base64 and sealed. gear_des_key and check_info
// mark it without a key, as real PUGC answers do.
func pugcV5Answer(t *testing.T) string {
	seed := base64.StdEncoding.EncodeToString([]byte("fixture-seed-0123"))
	model := map[string]any{
		"video_id": "v-pugc", "video_duration": 332.9, "url_expire": 1999999999, "key_seed": seed,
		"video_list": map[string]any{
			"video_2": map[string]any{
				"main_url":     sealURL(t, seed, "https://cdn.example/pugc-1080.mp4"),
				"backup_url":   base64.StdEncoding.EncodeToString([]byte("https://cdn.example/pugc-1080-b.mp4")),
				"gear_des_key": "0:MP4", "check_info": "c:0-3",
				"video_meta": map[string]any{"definition": "1080p", "codec_type": "bytevc1", "vwidth": 1080, "vheight": 1920, "bitrate": 2000000},
			},
			"video_1": map[string]any{
				"main_url":   "https://cdn.example/pugc-360.mp4",
				"definition": "360p", "codec_type": "bytevc1", "vwidth": 360, "vheight": 640,
			},
		},
	}
	return mustJSON(t, map[string]any{"code": 0, "data": map[string]any{pugcEpisode: map[string]any{"video_model": mustJSON(t, model)}}})
}

// dynamicLegacyAnswer is a legacy answer whose model is an object with a
// segmented, key-wrapped video and a separate audio track.
func dynamicLegacyAnswer(t *testing.T) string {
	model := map[string]any{
		"video_id": "v-dash", "video_duration": 60, "video_list": []any{},
		"dynamic_video": map[string]any{
			"dynamic_video_list": []any{map[string]any{
				"main_url":        base64.RawURLEncoding.EncodeToString([]byte("https://cdn.example/v-720.mp4")),
				"encrypt_info":    map[string]any{"spade_a": spadeFixture, "encryption_method": "cenc-aes-ctr"},
				"base_range_info": map[string]any{"init_range": "0-799", "index_range": "800-1199"},
				"video_meta":      map[string]any{"definition": "720p", "codec_type": "bytevc1", "vheight": 1280, "vtype": "dash"},
			}},
			"dynamic_audio_list": []any{map[string]any{
				"main_url":        "https://cdn.example/a.m4a",
				"backup_url":      base64.StdEncoding.EncodeToString([]byte("https://cdn.example/a-b.m4a")),
				"base_range_info": map[string]any{"init_range": "0-599", "index_range": "600-899"},
			}},
		},
	}
	return mustJSON(t, map[string]any{"code": 0, "data": map[string]any{"video_model": model}})
}

func TestResolvePlaybackFallsBackForNonComicContent(t *testing.T) {
	ctx := context.Background()

	t.Run("V5 under 1001 after the SDK's 101000", func(t *testing.T) {
		c, calls := newPlaybackTestClient(t, t.TempDir(), func(p playbackCall) string {
			if p.Key == "1001" {
				return pugcV5Answer(t)
			}
			return ""
		})
		pb, err := c.ResolvePlayback(ctx, pugcEpisode)
		if err != nil {
			t.Fatal(err)
		}
		got := calls()
		if len(got) != 2 || got[0].Key != "1004" || got[1].Key != "1001" {
			t.Fatalf("calls = %+v", got)
		}
		if len(pb.Streams) != 2 || pb.Protected || pb.KeyHex != "" {
			t.Fatalf("playback = %+v", pb)
		}
		s360, s1080 := pb.Streams[0], pb.Streams[1]
		if s360.URL != "https://cdn.example/pugc-360.mp4" || s360.Height != 640 || s360.Definition != "360p" {
			t.Fatalf("360p = %+v", s360)
		}
		if s1080.URL != "https://cdn.example/pugc-1080.mp4" || s1080.BackupURL != "https://cdn.example/pugc-1080-b.mp4" || s1080.Codec != "bytevc1" {
			t.Fatalf("1080p = %+v", s1080)
		}
		// The type it answered under is kept: the next resolve skips 1004.
		if _, err := c.ResolvePlayback(ctx, pugcEpisode); err != nil {
			t.Fatal(err)
		}
		if got := calls(); len(got) != 3 || got[2].Key != "1001" {
			t.Fatalf("second resolve calls = %+v", got)
		}
	})

	t.Run("legacy video_id_type 1 when V5 fails", func(t *testing.T) {
		c, calls := newPlaybackTestClient(t, t.TempDir(), func(p playbackCall) string {
			if p.IDType == 1 {
				return dynamicLegacyAnswer(t)
			}
			return ""
		})
		pb, err := c.ResolvePlayback(ctx, pugcEpisode)
		if err != nil {
			t.Fatal(err)
		}
		if got := calls(); len(got) != 3 || got[1].Key != "1001" || got[2].IDType != 1 {
			t.Fatalf("calls = %+v", got)
		}
		if !pb.Protected || pb.KeyHex != spadeFixtureKey {
			t.Fatalf("protected=%v key=%q", pb.Protected, pb.KeyHex)
		}
		if len(pb.Streams) != 1 || pb.Streams[0].URL != "https://cdn.example/v-720.mp4" || !pb.Streams[0].Dash ||
			pb.Streams[0].InitRange != "0-799" || pb.Streams[0].IndexRange != "800-1199" {
			t.Fatalf("streams = %+v", pb.Streams)
		}
		if pb.AudioURL != "https://cdn.example/a.m4a" || pb.AudioBackupURL != "https://cdn.example/a-b.m4a" ||
			pb.AudioInitRange != "0-599" || pb.AudioIndexRange != "600-899" {
			t.Fatalf("audio = %q %q %q %q", pb.AudioURL, pb.AudioBackupURL, pb.AudioInitRange, pb.AudioIndexRange)
		}
	})

	t.Run("original error when every route fails", func(t *testing.T) {
		c, calls := newPlaybackTestClient(t, t.TempDir(), func(playbackCall) string { return "" })
		if _, err := c.ResolvePlayback(ctx, pugcEpisode); !errors.Is(err, sdk.ErrContentUnavailable) {
			t.Fatalf("err = %v, want ErrContentUnavailable", err)
		}
		if got := calls(); len(got) != 3 {
			t.Fatalf("calls = %+v", got)
		}
	})

	t.Run("a comic the SDK resolves costs no extra request", func(t *testing.T) {
		c, calls := newPlaybackTestClient(t, t.TempDir(), func(p playbackCall) string {
			if p.Key == "1004" {
				return `{"code":0,"data":{"video_model":"{\"video_id\":\"v1\",\"video_list\":[{\"main_url\":\"https://cdn.example/comic.mp4\",\"video_meta\":{\"definition\":\"720p\",\"codec_type\":\"bytevc1\"}}]}"}}`
			}
			return pugcV5Answer(t)
		})
		pb, err := c.ResolvePlayback(ctx, "7100000000000201")
		if err != nil || len(pb.Streams) != 1 || pb.Streams[0].URL != "https://cdn.example/comic.mp4" {
			t.Fatalf("pb=%+v err=%v", pb, err)
		}
		if got := calls(); len(got) != 1 {
			t.Fatalf("calls = %+v", got)
		}
	})

	t.Run("a PUGC episode listed earlier skips 1004", func(t *testing.T) {
		c, calls := newPlaybackTestClient(t, t.TempDir(), func(p playbackCall) string {
			if p.Key == "1001" {
				return pugcV5Answer(t)
			}
			return ""
		})
		eps, err := c.ListEpisodes(ctx, pugcEpisode)
		if err != nil || len(eps) != 1 || eps[0].ContentType != ContentTypePUGC {
			t.Fatalf("eps=%+v err=%v", eps, err)
		}
		if _, err := c.ResolvePlayback(ctx, eps[0].ID); err != nil {
			t.Fatal(err)
		}
		if got := calls(); len(got) != 1 || got[0].Key != "1001" {
			t.Fatalf("calls = %+v", got)
		}
	})

	t.Run("no profile directory, no credentials", func(t *testing.T) {
		c, calls := newPlaybackTestClient(t, "", func(p playbackCall) string {
			if p.Key == "1001" {
				return pugcV5Answer(t)
			}
			return ""
		})
		if _, err := c.ResolvePlayback(ctx, pugcEpisode); err != nil {
			t.Fatal(err)
		}
		for _, p := range calls() {
			if p.fallback() && (p.Cookie != "" || p.Token != "") {
				t.Fatalf("fallback sent credentials: %+v", p)
			}
		}
	})
}
