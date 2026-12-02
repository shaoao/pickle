module douyin

go 1.27.3

require (
	github.com/andybalholm/brotli v1.3.0
	github.com/beilunyang/openhongguo v0.4.1
	github.com/coder/websocket v1.8.15
	github.com/ebitengine/purego v0.11.1
	github.com/egoist/mygo v0.10.1-0.20261117192005-fc0ae412ccd7
	github.com/gen2brain/h265 v0.2.7
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e
	golang.org/x/image v0.46.0
	golang.org/x/net v0.59.0
	golang.org/x/sys v0.48.0
	golang.org/x/text v0.43.0
)

require (
	github.com/ProtonMail/go-crypto v1.4.1 // indirect
	github.com/cloudflare/circl v1.6.2 // indirect
	github.com/go-text/typesetting v0.3.5 // indirect
	github.com/klauspost/compress v1.18.6 // indirect
	github.com/ulikunitz/xz v0.5.15 // indirect
	go.digitalxero.dev/rpm v0.3.4 // indirect
	golang.org/x/crypto v0.57.0 // indirect
)

tool github.com/egoist/mygo/cmd/mygo

// Temporary: upstream PR #25 (keep x-medusa on /novel/player/video_model/v1/,
// required by Hongguo since 2026-11-23), PR #26 (search series cards keep
// their series_cover), plus zeroing x-medusa device flags (playback rejects
// bit 8 in 04 05 since 2026-12-02), on margbug01/openhongguo's mydouyin
// branch. Remove once openhongguo releases them.
replace github.com/beilunyang/openhongguo => github.com/margbug01/openhongguo v0.4.2-0.20261202073047-cb2a78aaa519
