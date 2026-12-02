package hg

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"douyin/internal/hg/hgsign"
	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

const (
	pathPlaybackV5     = "/novel/player/multi_video_model/player/v1"
	pathPlaybackLegacy = "/novel/player/video_model/v1/"
)

// resolveFallbackPlayback asks the playback API for episodeID under content
// types other than the SDK's fixed 1004: the known type first, then PUGC on
// the V5 endpoint, then the legacy endpoint with video_id_type 1. It is
// anonymous: no account cookie or token is ever attached.
func (c *Client) resolveFallbackPlayback(ctx context.Context, episodeID string, contentType int) (Playback, error) {
	var keys []string
	if contentType > 0 && contentType != ContentTypeMotionComic {
		keys = append(keys, strconv.Itoa(contentType))
	}
	if pugc := strconv.Itoa(ContentTypePUGC); !slices.Contains(keys, pugc) {
		keys = append(keys, pugc)
	}
	var lastErr error
	for _, key := range keys {
		raw, err := c.fallbackPost(ctx, pathPlaybackV5, map[string]any{
			"biz_param": map[string]any{
				"detail_page_version": 0, "device_level": 1, "disable_digg_stat": false,
				"disable_video_relate_book": false, "need_all_video_definition": true,
				"need_mp4_align": false, "use_os_player": false, "use_server_dns": false, "video_platform": 1024,
			},
			"mixed_video_id_map": map[string][]string{key: {episodeID}},
			"dr_scene":           "player",
		})
		if err == nil {
			var pb Playback
			if pb, err = parseFallbackPlayback(raw, key, episodeID); err == nil {
				ct, _ := strconv.Atoi(key)
				c.noteContentType(episodeID, ct)
				return pb, nil
			}
		}
		if ctx.Err() != nil {
			return Playback{}, ctx.Err()
		}
		lastErr = err
	}
	raw, err := c.fallbackPost(ctx, pathPlaybackLegacy, map[string]any{
		"video_id": episodeID,
		"biz_param": map[string]any{
			"video_id_type":             1,
			"need_all_video_definition": true,
			"video_platform":            3,
		},
	})
	if err == nil {
		var pb Playback
		if pb, err = parseFallbackPlayback(raw, "", episodeID); err == nil {
			return pb, nil
		}
	}
	if ctx.Err() != nil {
		return Playback{}, ctx.Err()
	}
	return Playback{}, cmp.Or(err, lastErr)
}

// fallbackPost sends one signed, gzipped JSON request as the anonymous device
// and returns the body. Its headers carry no Cookie and no x-tt-token.
func (c *Client) fallbackPost(ctx context.Context, path string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	wire, err := gzipBytes(raw)
	if err != nil {
		return nil, err
	}
	dev, err := c.fallbackIdentity(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	query, headers := hgsign.SignPOST(path, deviceQueryPairs(dev), now, dev.DeviceID, appVersionName, wire, nil)

	c.mu.RLock()
	base, hc := cmp.Or(c.fallbackBase, accountAPIBase), c.fallbackClient
	direct := c.cfg.Direct
	c.mu.RUnlock()
	if hc == nil {
		hc = newFallbackHTTPClient(direct)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path+"?"+query, bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	d := dev.Device
	req.Header.Set("User-Agent", fmt.Sprintf("%s/%s (Linux; U; Android %s; zh_CN; %s; Build/%s; Cronet/TTNetVersion:8d40f833 2026-03-03 QuicVersion:21ac1950 2025-11-18)",
		appPackage, appVersionCode, d.OSVersion, d.Model, d.Build))
	req.Header.Set("Accept", "application/json; charset=utf-8,application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("x-ss-dp", appAID)
	req.Header.Set("lc", "101")
	req.Header.Set("x-reading-request", strconv.FormatInt(now, 10)+"-"+strconv.FormatInt(int64(mrand.Int32()), 10))

	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hg: playback fallback HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
}

// fallbackIdentity is the anonymous device the SDK registered, registering
// one first if there is none. The server answers an unregistered made-up
// device with an empty body (measured 2026-12-02).
func (c *Client) fallbackIdentity(ctx context.Context) (deviceIdentity, error) {
	c.mu.RLock()
	store, sc := c.profiles, c.sdk
	c.mu.RUnlock()
	return loadDeviceIdentity(ctx, store, func(ctx context.Context) {
		_, _ = sc.SearchCues(ctx)
	})
}

// parseFallbackPlayback reads a playback response the way the SDK's parser
// does, keeping the segment ranges and audio backup it drops. The model sits
// at data[ctKey][episodeID], data[episodeID] or data itself.
func parseFallbackPlayback(raw []byte, ctKey, episodeID string) (Playback, error) {
	var env struct {
		Code    json.RawMessage            `json:"code"`
		Data    map[string]json.RawMessage `json:"data"`
		Message string                     `json:"message"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return Playback{}, err
	}
	if code := strings.Trim(string(bytes.TrimSpace(env.Code)), `"`); code != "" && code != "0" {
		return Playback{}, fmt.Errorf("hg: playback fallback code %s", code)
	}
	entry := env.Data
	if group, ok := entry[ctKey]; ok && ctKey != "" {
		var grouped map[string]json.RawMessage
		if err := json.Unmarshal(group, &grouped); err != nil {
			return Playback{}, fmt.Errorf("hg: playback group is not an object: %w", err)
		}
		entry = grouped
	}
	if _, ok := entry["video_model"]; !ok {
		row, ok := entry[episodeID]
		if !ok {
			return Playback{}, errors.New("hg: playback model missing for requested episode")
		}
		var selected map[string]json.RawMessage
		if err := json.Unmarshal(row, &selected); err != nil {
			return Playback{}, fmt.Errorf("hg: playback entry is not an object: %w", err)
		}
		entry = selected
	}
	var envelopeExpiry int64
	for _, fields := range []map[string]json.RawMessage{entry, env.Data} {
		for _, name := range []string{"url_expire", "expire_time"} {
			var v flexNum
			if json.Unmarshal(fields[name], &v) == nil && envelopeExpiry == 0 && v > 0 {
				envelopeExpiry = int64(v)
			}
		}
	}
	body, err := videoModelObject(entry["video_model"])
	if err != nil {
		return Playback{}, err
	}
	var video struct {
		VideoID    flexText        `json:"video_id"`
		Duration   float64         `json:"video_duration"`
		URLExpire  flexNum         `json:"url_expire"`
		ExpireTime flexNum         `json:"expire_time"`
		KeySeed    string          `json:"key_seed"`
		VideoList  json.RawMessage `json:"video_list"`
		Dynamic    json.RawMessage `json:"dynamic_video"`
	}
	if err := json.Unmarshal(body, &video); err != nil {
		return Playback{}, fmt.Errorf("hg: playback model is not JSON: %w", err)
	}
	items, err := videoListItems(video.VideoList)
	if err != nil {
		return Playback{}, err
	}
	var audio *videoItem
	if len(items) == 0 {
		var dynamic struct {
			VideoList []videoItem `json:"dynamic_video_list"`
			AudioList []videoItem `json:"dynamic_audio_list"`
		}
		if raw := nonEmptyJSON(video.Dynamic); raw != nil {
			if err := json.Unmarshal(raw, &dynamic); err != nil {
				return Playback{}, fmt.Errorf("hg: playback dynamic model is not JSON: %w", err)
			}
		}
		items = dynamic.VideoList
		if len(dynamic.AudioList) > 0 {
			audio = &dynamic.AudioList[0]
		}
	}

	out := Playback{
		EpisodeID: episodeID,
		VideoID:   string(video.VideoID),
		Duration:  time.Duration(int(video.Duration+0.5)) * time.Second,
	}
	if exp := cmp.Or(int64(video.URLExpire), int64(video.ExpireTime), envelopeExpiry); exp > 0 {
		out.ExpiresAt = time.Unix(exp, 0)
	}
	var keyMaterial string
	protected := 0
	for _, it := range items {
		s := it.stream(video.KeySeed)
		if s.URL == "" {
			continue
		}
		if s.Protected {
			protected++
		}
		if keyMaterial == "" {
			keyMaterial = it.wrappedKey()
		}
		out.Streams = append(out.Streams, s)
	}
	if len(out.Streams) == 0 {
		return Playback{}, errors.New("hg: playback model unavailable")
	}
	if audio != nil {
		out.AudioURL, out.AudioBackupURL = audio.urls(video.KeySeed)
		out.AudioInitRange, out.AudioIndexRange = string(audio.Range.Init), string(audio.Range.Index)
	}
	// gear_des_key and check_info alone mark streams that are clear: PUGC
	// MP4s carrying only those have no encv, tenc or senc box (measured
	// 2026-12-02). Explicit encryption markers require a wrapped key.
	if protected == len(out.Streams) {
		if keyMaterial == "" {
			return Playback{}, sdk.ErrDRMProtected
		}
		key, err := sdk.ContentKey(&model.Playback{Protected: true, KeyMaterial: keyMaterial})
		if err != nil {
			return Playback{}, err
		}
		out.Protected, out.KeyHex = true, key.Hex
	}
	return out, nil
}

// videoModelObject unwraps video_model, sent as a JSON string or an object.
func videoModelObject(raw json.RawMessage) ([]byte, error) {
	b := bytes.TrimSpace(raw)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, fmt.Errorf("hg: playback model is not a string: %w", err)
		}
		b = bytes.TrimSpace([]byte(s))
	}
	if len(b) == 0 || b[0] != '{' {
		return nil, errors.New("hg: playback model missing")
	}
	return b, nil
}

// videoListItems reads video_list as an array, or as an object keyed by
// definition in sorted key order.
func videoListItems(raw json.RawMessage) ([]videoItem, error) {
	b := nonEmptyJSON(raw)
	if b == nil {
		return nil, nil
	}
	var list []videoItem
	if err := json.Unmarshal(b, &list); err == nil {
		return list, nil
	}
	var byKey map[string]videoItem
	if err := json.Unmarshal(b, &byKey); err != nil {
		return nil, fmt.Errorf("hg: playback video_list is invalid: %w", err)
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]videoItem, 0, len(keys))
	for _, k := range keys {
		it := byKey[k]
		if it.Definition == "" && it.Meta.Definition == "" {
			it.Definition = k
		}
		out = append(out, it)
	}
	return out, nil
}

type videoMeta struct {
	Definition  string `json:"definition"`
	Quality     string `json:"quality"`
	QualityDesc string `json:"quality_desc"`
	Codec       string `json:"codec_type"`
	Width       int    `json:"vwidth"`
	Height      int    `json:"vheight"`
	Bitrate     int64  `json:"bitrate"`
	Size        int64  `json:"size"`
	VType       string `json:"vtype"`
}

// videoItem is one representation. Its resolution fields sit on the item or
// in video_meta.
type videoItem struct {
	videoMeta
	Meta        videoMeta       `json:"video_meta"`
	MainURL     string          `json:"main_url"`
	BackupURL   string          `json:"backup_url"`
	BackupURL1  string          `json:"backup_url_1"`
	BackupURL2  string          `json:"backup_url_2"`
	HLS         json.RawMessage `json:"hls"`
	M3U8        string          `json:"m3u8"`
	Encrypt     json.RawMessage `json:"encrypt"`
	EncryptInfo json.RawMessage `json:"encrypt_info"`
	GearDESKey  string          `json:"gear_des_key"`
	SpadeA      string          `json:"spade_a"`
	Kid         string          `json:"kid"`
	CheckInfo   json.RawMessage `json:"check_info"`
	Encryption  string          `json:"encryption_method"`
	Range       struct {
		Init  flexText `json:"init_range"`
		Index flexText `json:"index_range"`
	} `json:"base_range_info"`
}

// urls decodes the item's addresses: the first that decodes, then the next
// one that differs from it.
func (it videoItem) urls(seed string) (main, backup string) {
	for _, v := range []string{it.MainURL, it.BackupURL, it.BackupURL1, it.BackupURL2} {
		u, err := decodePlaybackURL(v, seed)
		if err != nil {
			continue
		}
		if main == "" {
			main = u
		} else if u != main {
			return main, u
		}
	}
	return main, ""
}

func (it videoItem) stream(seed string) Stream {
	m := it.Meta
	s := Stream{
		Definition: firstNonEmpty(m.Definition, it.Definition),
		Quality:    firstNonEmpty(m.Quality, it.Quality, it.QualityDesc),
		Codec:      firstNonEmpty(m.Codec, it.Codec),
		Width:      cmp.Or(m.Width, it.Width),
		Height:     cmp.Or(m.Height, it.Height),
		Bitrate:    cmp.Or(m.Bitrate, it.Bitrate),
		Size:       cmp.Or(m.Size, it.Size),
		HLS:        jsonTruthy(it.HLS) || strings.TrimSpace(it.M3U8) != "",
		Dash:       strings.EqualFold(m.VType, "dash") || strings.EqualFold(it.VType, "dash"),
		InitRange:  string(it.Range.Init),
		IndexRange: string(it.Range.Index),
	}
	s.URL, s.BackupURL = it.urls(seed)
	s.Protected, s.Encryption = it.protection()
	if s.Definition == "" && strings.EqualFold(it.VType, "m3u8") {
		s.HLS = true
	}
	return s
}

// wrappedKey is the opaque wrapped content key (spade_a).
func (it videoItem) wrappedKey() string {
	if raw := nonEmptyJSON(it.EncryptInfo); raw != nil && raw[0] == '{' {
		var info struct {
			SpadeA string `json:"spade_a"`
		}
		if json.Unmarshal(raw, &info) == nil && strings.TrimSpace(info.SpadeA) != "" {
			return strings.TrimSpace(info.SpadeA)
		}
	}
	return strings.TrimSpace(it.SpadeA)
}

// protection reads the encryption markers; it returns only the scheme name.
func (it videoItem) protection() (bool, string) {
	method := strings.TrimSpace(it.Encryption)
	if raw := nonEmptyJSON(it.EncryptInfo); raw != nil {
		if raw[0] != '{' {
			return true, method
		}
		var info struct {
			Encrypt bool   `json:"encrypt"`
			Method  string `json:"encryption_method"`
			Kid     string `json:"kid"`
			SpadeA  string `json:"spade_a"`
		}
		if json.Unmarshal(raw, &info) == nil {
			method = cmp.Or(method, strings.TrimSpace(info.Method))
			if info.Encrypt || method != "" || info.Kid != "" || info.SpadeA != "" {
				return true, method
			}
		}
	}
	// gear_des_key and check_info appear on clear PUGC MP4s without encv/tenc/senc.
	protected := it.SpadeA != "" || it.Kid != "" || method != "" || jsonTruthy(it.Encrypt)
	return protected, method
}

// decodePlaybackURL takes a plain address, a base64 one, or a base64
// 0xa8 envelope AES-128-CBC encrypted under a key derived from key_seed.
func decodePlaybackURL(value, seed string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://") {
		return value, nil
	}
	raw, err := decodeURLBase64(value)
	if err != nil || len(raw) == 0 {
		return "", errors.New("hg: playback URL is not encoded data")
	}
	if raw[0] == 0xa8 {
		if len(raw) < 20 || raw[2] != 1 || raw[3] != 0 || (len(raw)-4)%aes.BlockSize != 0 {
			return "", errors.New("hg: playback URL envelope is invalid")
		}
		seedBytes, err := decodeURLBase64(seed)
		if err != nil || len(seedBytes) == 0 {
			return "", errors.New("hg: playback URL seed is missing or invalid")
		}
		first := sha512.Sum512(seedBytes)
		key := sha512.Sum512(append(first[:], urlSeedConstants...))
		block, err := aes.NewCipher(key[:16])
		if err != nil {
			return "", err
		}
		plain := make([]byte, len(raw)-4)
		cipher.NewCBCDecrypter(block, key[16:32]).CryptBlocks(plain, raw[4:])
		if pad := int(plain[len(plain)-1]); pad > 0 && pad <= aes.BlockSize {
			plain = plain[:len(plain)-pad]
		}
		raw = plain
	}
	decoded := strings.TrimSpace(strings.TrimRight(string(raw), "\x00"))
	if !strings.HasPrefix(decoded, "https://") && !strings.HasPrefix(decoded, "http://") {
		return "", errors.New("hg: playback URL has no HTTP(S) address")
	}
	return decoded, nil
}

var urlSeedConstants = []byte{
	0x4d, 0xd4, 0xc2, 0xe6, 0xb8, 0x31, 0x62, 0x09, 0x0e, 0x52, 0xb3, 0xc7, 0xa6, 0x73, 0x3b, 0xa4,
	0x1c, 0xb2, 0x46, 0x2b, 0x82, 0x9a, 0xb5, 0x8a, 0x19, 0x6b, 0x39, 0xdb, 0x57, 0x17, 0x75, 0x24,
	0xf4, 0x9b, 0xaf, 0x7f, 0x08, 0xe8, 0xd6, 0x8d, 0x26, 0xa7, 0x2e, 0x37, 0xc1, 0xa9, 0x5a, 0x2f,
	0x1f, 0x05, 0xa5, 0x18, 0x92, 0xae, 0xf2, 0x94, 0x97, 0x32, 0xb6, 0x2a, 0x38, 0xaa, 0xdd, 0x58,
}

func decodeURLBase64(value string) ([]byte, error) {
	value = strings.NewReplacer("+", "-", "/", "_").Replace(strings.TrimSpace(value))
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(value, "="))
}

func nonEmptyJSON(raw json.RawMessage) json.RawMessage {
	b := bytes.TrimSpace(raw)
	switch string(b) {
	case "", "null", `""`, "{}", "[]":
		return nil
	}
	return b
}

// jsonTruthy reads the spellings the model uses for a flag: true, 1, a
// non-blank string, or a non-empty object or array.
func jsonTruthy(raw json.RawMessage) bool {
	b := nonEmptyJSON(raw)
	if b == nil {
		return false
	}
	switch strings.ToLower(string(b)) {
	case "true", "1":
		return true
	}
	if b[0] == '"' {
		var s string
		return json.Unmarshal(b, &s) == nil && strings.TrimSpace(s) != ""
	}
	return b[0] == '{' || b[0] == '['
}

// flexText reads a string or a bare number as text.
type flexText string

func (t *flexText) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = flexText(strings.TrimSpace(s))
	} else if string(b) != "null" {
		*t = flexText(b)
	}
	return nil
}

// flexNum reads a number or a numeric string; anything else is 0.
type flexNum int64

func (n *flexNum) UnmarshalJSON(b []byte) error {
	var f float64
	if json.Unmarshal(bytes.Trim(bytes.TrimSpace(b), `"`), &f) == nil {
		*n = flexNum(f)
	}
	return nil
}
