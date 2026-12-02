package hg

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"time"
)

// ReservationEntry is a series reserved before it is out: what the 追剧 page
// shows of it, and whether a check has found it out since.
type ReservationEntry struct {
	SeriesID          string    `json:"series_id"`
	Title             string    `json:"title"`
	SeasonLabel       string    `json:"season_label,omitempty"` // 第2季, for one season of several
	CoverURL          string    `json:"cover_url,omitempty"`
	ExpectedPublishAt time.Time `json:"expected_publish_at,omitzero"`
	ExpectedText      string    `json:"expected_text,omitempty"` // 预计10月26日上线
	ReservedAt        time.Time `json:"reserved_at"`
	EpisodeCount      int       `json:"episode_count,omitempty"`
	// NotifiedAt is when a check first found episodes and told the user:
	// zero while the series is still to come.
	NotifiedAt time.Time `json:"notified_at,omitzero"`
	// SeenOnline is set once the user opens it after it came out, which
	// clears it from the unread count.
	SeenOnline bool `json:"seen_online,omitempty"`
}

// Online tells whether a check has found the series out.
func (e ReservationEntry) Online() bool { return !e.NotifiedAt.IsZero() }

type reservationFile struct {
	Entries []ReservationEntry `json:"entries"`
}

// ReservationStore keeps the reservations in a file of their own, written
// whole on every change: they change at a click or at a check, rarely.
type ReservationStore struct {
	mu      sync.RWMutex
	path    string
	entries map[string]ReservationEntry
}

// NewReservationStore reads the reservations at path; an empty path keeps
// them in memory only.
func NewReservationStore(path string) (*ReservationStore, error) {
	s := &ReservationStore{path: path, entries: map[string]ReservationEntry{}}
	if path == "" {
		return s, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f reservationFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	for _, e := range f.Entries {
		if e.SeriesID != "" {
			s.entries[e.SeriesID] = e
		}
	}
	return s, nil
}

// Reserve adds e, or refreshes what an earlier reservation of it shows,
// keeping when it was made and whether it is out.
func (s *ReservationStore) Reserve(e ReservationEntry, now time.Time) error {
	if e.SeriesID == "" {
		return fmt.Errorf("hg: missing series id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.entries[e.SeriesID]; ok {
		e.ReservedAt, e.NotifiedAt, e.SeenOnline = old.ReservedAt, old.NotifiedAt, old.SeenOnline
		e.EpisodeCount = max(e.EpisodeCount, old.EpisodeCount)
	} else {
		e.ReservedAt, e.NotifiedAt, e.SeenOnline = now, time.Time{}, false
	}
	s.entries[e.SeriesID] = e
	return s.saveLocked()
}

// Unreserve drops the reservation of seriesID.
func (s *ReservationStore) Unreserve(seriesID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[seriesID]; !ok {
		return nil
	}
	delete(s.entries, seriesID)
	return s.saveLocked()
}

// Get is the reservation of seriesID.
func (s *ReservationStore) Get(seriesID string) (ReservationEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[seriesID]
	return e, ok
}

// List is every reservation in the order the 追剧 page shows them: the ones
// out and not yet opened, newest first; those to come, the soonest first and
// the undated last; then the ones out and opened, newest first.
func (s *ReservationStore) List() []ReservationEntry {
	s.mu.RLock()
	out := make([]ReservationEntry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e)
	}
	s.mu.RUnlock()
	group := func(e ReservationEntry) int {
		switch {
		case e.Online() && !e.SeenOnline:
			return 0
		case !e.Online():
			return 1
		}
		return 2
	}
	slices.SortFunc(out, func(x, y ReservationEntry) int {
		if c := cmp.Compare(group(x), group(y)); c != 0 {
			return c
		}
		c := y.NotifiedAt.Compare(x.NotifiedAt)
		if !x.Online() {
			c = cmp.Compare(publishOrder(x), publishOrder(y))
		}
		return cmp.Or(c, cmp.Compare(x.SeriesID, y.SeriesID))
	})
	return out
}

// publishOrder sorts the announced release dates, the undated last.
func publishOrder(e ReservationEntry) int64 {
	if e.ExpectedPublishAt.IsZero() {
		return math.MaxInt64
	}
	return e.ExpectedPublishAt.Unix()
}

// Upcoming is the series IDs still to come, for a check to ask about.
func (s *ReservationStore) Upcoming() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []string
	for id, e := range s.entries {
		if !e.Online() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// UnreadOnlineCount is how many came out and are not yet opened.
func (s *ReservationStore) UnreadOnlineCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, e := range s.entries {
		if e.Online() && !e.SeenOnline {
			n++
		}
	}
	return n
}

// MarkOnline records that seriesID is out with episodes, at now. newly is
// true only the first time, which is when the user is to be told: checks
// after it, or of a series not reserved, change nothing but the count.
func (s *ReservationStore) MarkOnline(seriesID string, episodes int, now time.Time) (e ReservationEntry, newly bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[seriesID]
	if !ok || episodes <= 0 || (e.Online() && e.EpisodeCount == episodes) {
		return e, false, nil
	}
	newly = !e.Online()
	if newly {
		e.NotifiedAt = now
	}
	e.EpisodeCount = episodes
	s.entries[seriesID] = e
	return e, newly, s.saveLocked()
}

// MarkSeenOnline records that the user opened seriesID after it came out.
func (s *ReservationStore) MarkSeenOnline(seriesID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[seriesID]
	if !ok || !e.Online() || e.SeenOnline {
		return nil
	}
	e.SeenOnline = true
	s.entries[seriesID] = e
	return s.saveLocked()
}

func (s *ReservationStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	f := reservationFile{Entries: make([]ReservationEntry, 0, len(s.entries))}
	for _, e := range s.entries {
		f.Entries = append(f.Entries, e)
	}
	slices.SortFunc(f.Entries, func(x, y ReservationEntry) int { return x.ReservedAt.Compare(y.ReservedAt) })
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.path, data)
}
