package hg

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestReservationStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profile")
	path := filepath.Join(dir, "hongguo-reservations.json")
	s, err := NewReservationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	for _, e := range []ReservationEntry{
		{SeriesID: "1001", Title: "未定档", ExpectedText: ""},
		{SeriesID: "1002", Title: "后天上", ExpectedPublishAt: t0.Add(48 * time.Hour)},
		{SeriesID: "1003", Title: "明天上", ExpectedPublishAt: t0.Add(24 * time.Hour), SeasonLabel: "第2季"},
	} {
		if err := s.Reserve(e, t0); err != nil {
			t.Fatal(err)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file %v, err %v; want 0600", fi.Mode(), err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir %v, err %v; want 0700", fi.Mode(), err)
	}

	// Found out: told once, however often the check finds it after.
	if e, newly, err := s.MarkOnline("1003", 40, t0.Add(25*time.Hour)); err != nil || !newly || e.EpisodeCount != 40 {
		t.Fatalf("first MarkOnline = %+v, %v, %v", e, newly, err)
	}
	if _, newly, _ := s.MarkOnline("1003", 40, t0.Add(26*time.Hour)); newly {
		t.Fatal("told twice")
	}
	if _, newly, _ := s.MarkOnline("1003", 60, t0.Add(27*time.Hour)); newly {
		t.Fatal("told again as more episodes came")
	}
	if _, newly, _ := s.MarkOnline("1001", 0, t0); newly {
		t.Fatal("told of a series with no episodes yet")
	}
	if _, newly, _ := s.MarkOnline("9999", 10, t0); newly {
		t.Fatal("told of a series not reserved")
	}

	// Reserving again keeps when it was made and that it is out.
	if err := s.Reserve(ReservationEntry{SeriesID: "1003", Title: "明天上（新标题）"}, t0.Add(30*time.Hour)); err != nil {
		t.Fatal(err)
	}

	s, err = NewReservationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := s.Get("1003")
	if !ok || !e.Online() || e.EpisodeCount != 60 || !e.ReservedAt.Equal(t0) || e.Title != "明天上（新标题）" || e.SeasonLabel != "" {
		t.Fatalf("reloaded = %+v, %v", e, ok)
	}
	if _, newly, _ := s.MarkOnline("1003", 60, t0.Add(31*time.Hour)); newly {
		t.Fatal("told again after a restart")
	}
	if got := s.Upcoming(); len(got) != 2 || got[0] != "1001" || got[1] != "1002" {
		t.Fatalf("Upcoming = %v", got)
	}

	var order []string
	for _, e := range s.List() {
		order = append(order, e.SeriesID)
	}
	if want := []string{"1003", "1002", "1001"}; !slices.Equal(order, want) {
		t.Fatalf("List order = %v, want %v (out and unread, then the soonest, the undated last)", order, want)
	}

	if n := s.UnreadOnlineCount(); n != 1 {
		t.Fatalf("UnreadOnlineCount = %d", n)
	}
	if err := s.MarkSeenOnline("1003"); err != nil {
		t.Fatal(err)
	}
	if n := s.UnreadOnlineCount(); n != 0 {
		t.Fatalf("UnreadOnlineCount after seen = %d", n)
	}
	order = order[:0]
	for _, e := range s.List() {
		order = append(order, e.SeriesID)
	}
	if want := []string{"1002", "1001", "1003"}; !slices.Equal(order, want) {
		t.Fatalf("List order after seen = %v, want %v", order, want)
	}

	if err := s.Unreserve("1002"); err != nil {
		t.Fatal(err)
	}
	s, err = NewReservationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("1002"); ok {
		t.Fatal("unreserved entry back after reload")
	}
	if n := len(s.List()); n != 2 {
		t.Fatalf("%d entries after unreserve, want 2", n)
	}
}
