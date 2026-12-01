package app

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"douyin/internal/bili"
	"douyin/internal/dy"
	"github.com/egoist/mygo/ui"
)

var biliMentionColor = ui.Hex("#4aa3df")

// biliLevelColors are the colors of Bilibili's LV0 to LV6 badges.
var biliLevelColors = [...]ui.Color{
	ui.Hex("#9499a0"), ui.Hex("#9499a0"), ui.Hex("#7bcd9b"), ui.Hex("#6ec3e0"),
	ui.Hex("#feb87f"), ui.Hex("#ff8c3f"), ui.Hex("#f04c49"),
}

func (a *app) biliCommentItem(c *ui.Context, b *biliApp, bp *biliPlayer, f *biliCommentFeed, cm bili.Comment) {
	ui.Column(c.Key(fmt.Sprintf("bcm:%d", cm.RPID))).Padding(14, cmPadX, 0, cmPadX).Children(func() {
		ui.Row(c).Gap(cmGap).AlignItems(ui.Start).Children(func() {
			a.biliCommenterAvatar(c, b, cm, cmAvatar)
			ui.Column(c).Gap(6).Grow(1).Shrink(1).MinWidth(0).Children(func() {
				a.biliCommenterLine(c, bp, cm, cmText-2)
				a.biliCommentText(c, b, f, cm, cmText)
				a.biliCommentPictures(c, b, cm)
				a.biliCommentMeta(c, bp, f, cm, cm.RPID)
				a.biliCommentReplies(c, b, bp, f, cm)
			})
		})
		ui.Box(c).Height(1).Background(pal.hairline).Margin(14, 0, 0, cmAvatar+cmGap)
	})
}

func (a *app) biliReplyItem(c *ui.Context, b *biliApp, bp *biliPlayer, f *biliCommentFeed, root int64, cm bili.Comment) {
	ui.Row(c.Key(fmt.Sprintf("bcr:%d", cm.RPID))).Gap(10).AlignItems(ui.Start).Children(func() {
		a.biliCommenterAvatar(c, b, cm, cmReplyAvatar)
		ui.Column(c).Gap(4).Grow(1).Shrink(1).MinWidth(0).Children(func() {
			a.biliCommenterLine(c, bp, cm, cmReplyText-2)
			a.biliCommentText(c, b, f, cm, cmReplyText)
			a.biliCommentPictures(c, b, cm)
			a.biliCommentMeta(c, bp, f, cm, root)
		})
	})
}

func (a *app) biliCommenterAvatar(c *ui.Context, b *biliApp, cm bili.Comment, size float32) {
	btn := ui.ButtonBase(c.Key(fmt.Sprintf("bcm-av:%d", cm.RPID))).Size(size, size).Radius(size / 2).Clip().
		FocusRing(false).Cursor(ui.CursorPointer).Label("查看 " + cm.Author + " 的主页")
	btn.Children(func() {
		a.biliAvatar(c, b, cm.Avatar, cm.Author, size)
	})
	if btn.Clicked() {
		a.biliOpenSpace(cm.MID, cm.Author, cm.Avatar)
	}
}

// biliCommenterLine is who wrote cm (and whom it answers), with their
// level, and whether they uploaded the video or it is pinned.
func (a *app) biliCommenterLine(c *ui.Context, bp *biliPlayer, cm bili.Comment, size float32) {
	ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
		a.biliCommenterName(c, fmt.Sprintf("bcm-name:%d", cm.RPID), cm.Author, cm.MID, cm.VIP, size)
		if cm.Level > 0 && cm.Level < len(biliLevelColors) {
			biliTag(c, fmt.Sprintf("LV%d", cm.Level), white, biliLevelColors[cm.Level])
		}
		if bp != nil && cm.MID > 0 && cm.MID == bp.video.Owner.MID {
			biliTag(c, "UP", white, biliAccent)
		}
		if cm.ReplyTo != "" {
			ui.Text(c, "▸").FontSize(size - 1).TextColor(pal.faint)
			a.biliCommenterName(c, fmt.Sprintf("bcm-to:%d", cm.RPID), cm.ReplyTo, cm.ReplyToMID, false, size)
		}
		if cm.Pinned {
			biliTag(c, "置顶", biliAccent, biliAccent.Alpha(0.14))
		}
	})
}

func (a *app) biliCommenterName(c *ui.Context, key, name string, mid int64, vip bool, size float32) {
	name = biliFirstNonEmpty(name, "B站用户")
	color := onOff(vip, biliAccent, pal.muted)
	if mid <= 0 {
		ui.Text(c, name).FontSize(size).FontWeight(600).TextColor(color).SingleLine().Shrink(1).MinWidth(0)
		return
	}
	btn := ui.ButtonBase(c.Key(key)).Radius(4).FocusRing(false).Cursor(ui.CursorPointer).Shrink(1).MinWidth(0).
		Label("查看 " + name + " 的主页")
	btn.Children(func() {
		t := ui.Text(c, name).FontSize(size).FontWeight(600).TextColor(onOff(btn.Hovered() && !vip, pal.strong, color)).SingleLine()
		if btn.Hovered() {
			t.Underline()
		}
	})
	if btn.Clicked() {
		a.biliOpenSpace(mid, name, "")
	}
}

func biliTag(c *ui.Context, text string, fg, bg ui.Color) {
	ui.Row(c).Height(16).PaddingX(4).Radius(3).AlignItems(ui.Center).Background(bg).Children(func() {
		ui.Text(c, text).FontSize(10).FontWeight(700).TextColor(fg).SingleLine()
	})
}

// biliFoldLines is how many lines a long comment shows until unfolded, as
// on bilibili.com.
const biliFoldLines = 6

// biliCommentLong reports whether text likely runs past biliFoldLines in
// the comment drawer, which fits about 20 CJK characters a line at cmText.
func biliCommentLong(text string) bool {
	lines := 0
	for _, line := range strings.Split(text, "\n") {
		lines += max(1, (utf8.RuneCountInString(line)+19)/20)
	}
	return lines > biliFoldLines
}

// biliCommentText is cm's text with its emotes drawn in it and its
// @mentions linking to the users' spaces, folded when long until unfolded.
// Folded, it offers 展开 only when its lines laid out run past the fold:
// an unseen copy of it whole, under it, measures how tall that is.
func (a *app) biliCommentText(c *ui.Context, b *biliApp, f *biliCommentFeed, cm bili.Comment, size float32) {
	long := biliCommentLong(cm.Content) // may run past the fold: worth measuring
	folded := long && !f.unfolded[cm.RPID]
	lines := 0
	if folded {
		lines = biliFoldLines
	}
	cut := !folded && long // unfolded only once it was found cut
	ui.Column(c.Key(fmt.Sprintf("bcm-body:%d", cm.RPID))).AlignItems(ui.Stretch).Children(func() {
		shown := ui.Column(c.Key("shown")).AlignItems(ui.Stretch)
		shown.Children(func() { a.biliCommentRuns(c, b, cm, size, lines) })
		if folded {
			whole := ui.Column(c.Key("whole")).Absolute().Top(0).Left(0).Right(0).AlignItems(ui.Stretch).Opacity(0).PassThrough().AccessHidden(true)
			whole.Children(func() { a.biliCommentRuns(c, b, cm, size, 0) })
			cut = whole.Bounds().H > shown.Bounds().H+1
		}
	})
	if cut && biliTextButton(c, fmt.Sprintf("bcm-fold:%d", cm.RPID), onOff(folded, "展开", "收起")) {
		if f.unfolded == nil {
			f.unfolded = map[int64]bool{}
		}
		f.unfolded[cm.RPID] = lines > 0
	}
}

// biliLinkPattern finds the web addresses and BV video IDs written in a
// comment's text.
var biliLinkPattern = regexp.MustCompile(`https?://[A-Za-z0-9\-._~:/?#\[\]@!$&'()*+,;=%]+|\bBV1[0-9A-Za-z]{9}\b`)

// biliLinkify splits the web addresses and BV IDs out of segs' plain text
// into SegmentURL runs; a comment with no segments is its content as one run.
func biliLinkify(segs []bili.CommentSegment, content string) []bili.CommentSegment {
	if len(segs) == 0 && content != "" {
		segs = []bili.CommentSegment{{Kind: bili.SegmentText, Text: content}}
	}
	var out []bili.CommentSegment
	for _, s := range segs {
		if s.Kind != bili.SegmentText {
			out = append(out, s)
			continue
		}
		rest := s.Text
		for _, m := range biliLinkPattern.FindAllStringIndex(s.Text, -1) {
			at := m[0] - (len(s.Text) - len(rest))
			link := strings.TrimRight(rest[at:at+m[1]-m[0]], ".,;:!?)]}")
			if at > 0 {
				out = append(out, bili.CommentSegment{Kind: bili.SegmentText, Text: rest[:at]})
			}
			out = append(out, bili.CommentSegment{Kind: bili.SegmentURL, Text: link})
			rest = rest[at+len(link):]
		}
		if rest != "" {
			out = append(out, bili.CommentSegment{Kind: bili.SegmentText, Text: rest})
		}
	}
	return out
}

// biliCommentRuns is cm's text, its emotes drawn in it, its @mentions
// opening the users' spaces, the words Bilibili links to its search
// searching in the app, and its web addresses and videos where they point
// (biliFollowLink): Bilibili's in the app, the rest in the browser.
func (a *app) biliCommentRuns(c *ui.Context, b *biliApp, cm bili.Comment, size float32, lines int) {
	segs := biliLinkify(cm.Segments, cm.Content)
	if len(segs) == 0 {
		return
	}
	isLink := func(s bili.CommentSegment) bool {
		return s.Kind == bili.SegmentMention || s.Kind == bili.SegmentURL || s.Kind == bili.SegmentSearch
	}
	if len(segs) == 1 && segs[0].Kind == bili.SegmentText {
		ui.Text(c, cm.Content).FontSize(size).LineHeight(cmLineHeight).TextColor(pal.text).MaxLines(lines)
		return
	}
	pics := emojiPics{}
	offset := 0
	spans := func(run []bili.CommentSegment) []ui.Span {
		out := make([]ui.Span, 0, len(run))
		for _, s := range run {
			if s.Kind == bili.SegmentEmote {
				if b != nil && b.img != nil {
					pics[offset] = b.img.getSized(s.URL, emojiEdge)
				}
				out = append(out, ui.Span{Text: "\uFFFC", ObjectWidth: size * 1.4, ObjectHeight: size * 1.4, ObjectDescent: size * 0.3})
				offset++
				continue
			}
			out = append(out, ui.Span{Text: s.Text, Size: size})
			offset += utf8.RuneCountInString(s.Text)
		}
		return out
	}
	head := 0
	for head < len(segs) && !isLink(segs[head]) {
		head++
	}
	ui.RichText(c, spans(segs[:head])...).FontSize(size).LineHeight(cmLineHeight).TextColor(pal.text).MaxLines(lines).Label(cm.Content).DrawObjects(pics.draw).Children(func() {
		for i := head; i < len(segs); {
			if s := segs[i]; isLink(s) {
				offset += utf8.RuneCountInString(s.Text)
				if ui.Link(c.Key(fmt.Sprintf("bcm-link:%d:%d", cm.RPID, i)), s.Text, "").FontSize(size).TextColor(biliMentionColor).DecorationColor(noUnderline).Clicked() {
					switch s.Kind {
					case bili.SegmentMention:
						a.biliOpenSpace(s.MID, strings.TrimPrefix(s.Text, "@"), "")
					case bili.SegmentSearch:
						a.biliSearchWord(s.Text)
					default:
						a.biliFollowLink(biliFirstNonEmpty(s.URL, s.Text))
					}
				}
				i++
				continue
			}
			j := i
			for j < len(segs) && !isLink(segs[j]) {
				j++
			}
			ui.RichText(c, spans(segs[i:j])...)
			i = j
		}
	})
}

// biliCommentPictures are cm's pictures: one in its own shape, several as
// a row of squares. A click opens them at full size in the app's viewer.
func (a *app) biliCommentPictures(c *ui.Context, b *biliApp, cm bili.Comment) {
	if len(cm.Pictures) == 0 {
		return
	}
	ui.Row(c).Gap(6).Margin(2, 0, 0, 0).Children(func() {
		for i, p := range cm.Pictures[:min(3, len(cm.Pictures))] {
			w, h := float32(84), float32(84)
			if len(cm.Pictures) == 1 && p.Width > 0 && p.Height > 0 {
				s := 150 / float32(max(p.Width, p.Height))
				w, h = float32(p.Width)*s, float32(p.Height)*s
			}
			btn := ui.ButtonBase(c.Key(fmt.Sprintf("bcm-pic:%d:%d", cm.RPID, i))).Size(w, h).Radius(8).Clip().
				Background(pal.press).FocusRing(false).Cursor(ui.CursorPointer).Label("查看评论图片")
			btn.Children(func() {
				if b != nil && b.img != nil {
					if bmp := b.img.getSized(bili.ResizeImageURL(p.URL, 300, 300), commentPicEdge); bmp != nil {
						ui.Image(c, bmp).Size(w, h).Fit(ui.Cover)
					}
				}
				if i == 2 && len(cm.Pictures) > 3 {
					ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Background(ui.RGBA(0, 0, 0, 0.45)).Center().Children(func() {
						ui.Text(c, fmt.Sprintf("+%d", len(cm.Pictures)-3)).FontSize(15).FontWeight(700).TextColor(white)
					})
				}
			})
			if btn.Clicked() && b != nil {
				pics := make([]dy.CommentPic, len(cm.Pictures))
				for j, q := range cm.Pictures {
					pics[j] = dy.CommentPic{Thumb: bili.ResizeImageURL(q.URL, 300, 300), Origin: q.URL}
				}
				a.openPicViewer(b.img, pics, i)
			}
		}
	})
}

// biliCommentMeta is when and where from cm was written, beside its reply
// and like buttons. A reply answers it within the thread of root.
func (a *app) biliCommentMeta(c *ui.Context, bp *biliPlayer, f *biliCommentFeed, cm bili.Comment, root int64) {
	ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
		meta := ago(cm.Created, time.Now())
		if cm.Location != "" {
			meta = strings.TrimPrefix(meta+" · "+cm.Location, " · ")
		}
		ui.Text(c, meta).FontSize(cmSmall).TextColor(pal.faint).SingleLine().Grow(1).Shrink(1).MinWidth(0)
		rb := ui.ButtonBase(c.Key(fmt.Sprintf("bcm-rbtn:%d", cm.RPID))).PaddingX(6).Height(26).Radius(6).Center().
			FocusRing(false).Label("回复评论")
		rb.Children(func() {
			ui.Text(c, "回复").FontSize(cmSmall).TextColor(onOff(rb.Hovered(), pal.text, pal.faint))
		})
		if rb.Clicked() {
			bp.cmReplyRoot = root
			bp.cmReplyParent = cm.RPID
			bp.cmReplyToName = cm.Author
			bp.cmWantFocus = true
		}
		lb := ui.ButtonBase(c.Key(fmt.Sprintf("bcm-like:%d", cm.RPID))).Row().Gap(4).PaddingX(6).Height(26).Radius(6).
			AlignItems(ui.Center).FocusRing(false).Label(onOff(cm.Liked, "取消点赞评论", "点赞评论"))
		color := onOff(cm.Liked, pal.accent, onOff(lb.Hovered(), pal.text, pal.faint))
		lb.Children(func() {
			ui.Icon(c, onOff(cm.Liked, iconHeartFill, iconHeart)).Size(14, 14).TextColor(color)
			if cm.Likes > 0 {
				ui.Text(c, biliCount(cm.Likes)).FontSize(cmSmall).TextColor(color)
			}
		})
		if lb.Clicked() {
			a.biliToggleCommentLike(f, cm.RPID)
		}
	})
}

// biliCommentReplies are the replies under cm: those Bilibili previews
// with it, or its whole thread once opened.
func (a *app) biliCommentReplies(c *ui.Context, b *biliApp, bp *biliPlayer, f *biliCommentFeed, cm bili.Comment) {
	th := f.threads[cm.RPID]
	open := th != nil && th.open
	subs := cm.PreviewReplies
	if open {
		subs = th.items
	}
	more := !open && cm.ReplyCount > int64(len(subs))
	if len(subs) == 0 && !open {
		if more && biliTextButton(c, fmt.Sprintf("bcm-rep:%d", cm.RPID), fmt.Sprintf("共 %d 条回复 ›", cm.ReplyCount)) {
			a.biliToggleReplyThread(f, cm.RPID)
		}
		return
	}
	ui.Column(c.Key(fmt.Sprintf("bcm-th:%d", cm.RPID))).Margin(4, 0, 0, 0).Padding(12, 12, 8, 12).Gap(14).Radius(8).
		Background(pal.hover).Children(func() {
		for _, sub := range subs {
			a.biliReplyItem(c, b, bp, f, cm.RPID, sub)
		}
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			switch {
			case open && th.loading:
				ui.Text(c, "正在加载回复…").FontSize(cmLink).TextColor(pal.faint)
			case open && th.err != "":
				ui.Text(c, th.err).FontSize(cmLink).TextColor(pal.accent).Shrink(1)
			case open && th.hasMore:
				if biliTextButton(c, fmt.Sprintf("bcm-more:%d", cm.RPID), "加载更多回复") {
					a.biliLoadReplies(f, cm.RPID, th)
				}
			}
			label := fmt.Sprintf("共 %d 条回复 ›", cm.ReplyCount)
			if open {
				label = "收起回复"
			}
			if (more || open) && biliTextButton(c, fmt.Sprintf("bcm-rep:%d", cm.RPID), label) {
				a.biliToggleReplyThread(f, cm.RPID)
			}
		})
	})
}

func biliTextButton(c *ui.Context, key, label string) bool {
	btn := ui.ButtonBase(c.Key(key)).Height(26).PaddingX(4).Margin(0, 0, 0, -4).Radius(5).AlignItems(ui.Center).AlignSelf(ui.Start).FocusRing(false).Label(label)
	btn.Children(func() {
		ui.Text(c, label).FontSize(cmLink).FontWeight(600).TextColor(onOff(btn.Hovered(), pal.strong, biliMentionColor)).SingleLine()
	})
	return btn.Clicked()
}
