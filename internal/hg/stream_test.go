package hg

import (
	"slices"
	"testing"
)

func TestSelectStreamSkipsBytevc2(t *testing.T) {
	for codec, want := range map[string]bool{
		"bytevc2": false, "ByteVC2": false, "vvc": false, "vvc1": false, "vvi1": false, "h.266": false, "H266": false,
		"": true, "h264": true, "avc1": true, "bytevc1": true, "hevc": true, "h265": true,
	} {
		if got := IsSupportedCodec(codec); got != want {
			t.Errorf("IsSupportedCodec(%q) = %v", codec, got)
		}
	}

	// The comic answer with device_level 3: everything below 1080p is bytevc2.
	pb := Playback{Streams: []Stream{
		{Definition: "360p", Codec: "bytevc2", Height: 640, URL: "https://cdn.example/360.mp4"},
		{Definition: "540p", Codec: "bytevc2", Height: 960, URL: "https://cdn.example/540.mp4"},
		{Definition: "720p", Codec: "bytevc2", Height: 1280, URL: "https://cdn.example/720.mp4", BackupURL: "https://cdn.example/720b.mp4"},
		{Definition: "1080p", Codec: "bytevc1", Height: 1920, URL: "https://cdn.example/1080.mp4"},
	}}
	chosen, candidates := SelectStream(pb, "720p", false)
	if chosen.Definition != "1080p" || chosen.Codec != "bytevc1" {
		t.Fatalf("720p chose %+v", chosen)
	}
	if !slices.Equal(candidates, []string{"https://cdn.example/1080.mp4"}) {
		t.Fatalf("candidates = %v", candidates)
	}

	for i := range pb.Streams {
		pb.Streams[i].Codec = "bytevc2"
	}
	if got := PlayableStreams(pb); len(got) != 4 {
		t.Fatalf("all-bytevc2 PlayableStreams = %d streams", len(got))
	}
	chosen, candidates = SelectStream(pb, "720p", true)
	if chosen.Definition != "720p" || len(candidates) != 5 {
		t.Fatalf("all-bytevc2 chose %+v candidates %v", chosen, candidates)
	}
}
