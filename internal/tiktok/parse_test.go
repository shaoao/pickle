package tiktok

import (
	"encoding/json"
	"testing"

	"douyin/internal/media"
)

func TestParseItemsLoudness(t *testing.T) {
	for _, tc := range []struct {
		name, volume string
		want         media.LoudnessMeta
	}{
		{"volumeInfo", `,"volumeInfo":{"Loudness":-15.3,"Peak":0.79433}`, media.LoudnessMeta{Valid: true, LUFS: -15.3, Peak: 0.79433}},
		{"loudness without peak", `,"volumeInfo":{"Loudness":-9.2}`, media.LoudnessMeta{Valid: true, LUFS: -9.2}},
		{"absent", ``, media.LoudnessMeta{}},
		{"peak without loudness", `,"volumeInfo":{"Peak":1}`, media.LoudnessMeta{}},
	} {
		var items []ttItem
		raw := `[{"id":"7198206283571285294","video":{"playAddr":"https://v16-webapp-prime.tiktok.com/video/a.mp4"` + tc.volume + `}}]`
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if vs := parseItems(items); len(vs) != 1 || vs[0].Loudness != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, vs, tc.want)
		}
	}
}
