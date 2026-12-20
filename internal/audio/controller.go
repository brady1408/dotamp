package audio

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/brady1408/dotamp/internal/library"
)

const prefetchAhead = 10 * time.Second

// restartAfter is how far into a song p restarts it instead of going back.
var restartAfter = 3 * time.Second

// backWindow: a p this soon after p restarted a song goes to the previous
// one, however far the restarted song has played. The deck takes a moment
// to show the restart, so people press again a beat later.
const backWindow = 5 * time.Second

// Controller joins the queue, the library, and the engine: it opens streams,
// advances on track end, prefetches the next track, and reports skips.
type Controller struct {
	lib    library.Library
	eng    *Engine
	notify func(string)

	qmu sync.Mutex // guards q and mix; the ui goroutine and Run both touch them
	q   Queue
	mix mixer

	mu        sync.Mutex // guards current, has, nextID, nextTrack, retried
	current   library.Track
	has       bool
	nextID    string        // track whose source is queued in the engine, "" if none
	nextTrack library.Track // that track, for the handover
	retried   string        // track ID whose stream was already reopened once
	curBy     string        // who asked for the current track; "" for the DJ
	curName   string
	reported  bool // the current track's end has been reported
	onEnd     func(t library.Track, played time.Duration, by, name string)
	onStart   func(t library.Track, by, name string)
	restarted time.Time // when p last restarted the current song
	onChange  func()    // told after any queue or lane change
}

func NewController(lib library.Library, eng *Engine, notify func(string)) *Controller {
	c := &Controller{lib: lib, eng: eng, notify: notify}
	c.mix.fedPos = -1
	return c
}

// SetMaxPending caps the songs one requester may have waiting; 0 = unlimited.
func (c *Controller) SetMaxPending(n int) { c.withQ(func(*Queue) { c.mix.max = n }) }

// SetTrackEnd is told every track that stops being current: how much of
// it was heard and who asked for it.
func (c *Controller) SetTrackEnd(fn func(t library.Track, played time.Duration, by, name string)) {
	c.mu.Lock()
	c.onEnd = fn
	c.mu.Unlock()
}

// Request queues songs for someone in the room. With nothing playing it
// starts the first one at once.
func (c *Controller) Request(ctx context.Context, by, name string, ts []library.Track) (int, error) {
	var pending int
	var refused, fed, startNow bool
	c.withQ(func(q *Queue) {
		pending = c.mix.waiting(by)
		if c.mix.max > 0 && pending+len(ts) > c.mix.max {
			refused = true
			return
		}
		l := c.mix.lane(by, name)
		l.Tracks = append(l.Tracks, ts...)
		pending = c.mix.waiting(by)
		c.mu.Lock()
		playing := c.has
		c.mu.Unlock()
		if c.mix.feed(q) {
			fed = true
			if !playing {
				q.Jump(c.mix.fedPos) // a played-out queue left the cursor on its last song
				startNow = true
			}
		}
	})
	if refused {
		return pending, ErrTooManyPending
	}
	defer c.changed()
	if fed {
		c.dropPrefetch() // the DJ's next may already be queued in the engine
	}
	if startNow {
		// The request outlives the slash command that carried it.
		return pending, c.start(context.WithoutCancel(ctx))
	}
	return pending, nil
}

// Pending is every lane with its waiting songs, in rotation order.
func (c *Controller) Pending() (ls []Lane) {
	c.withQ(func(*Queue) {
		for _, l := range c.mix.lanes {
			ls = append(ls, Lane{By: l.By, Name: l.Name, Tracks: append([]library.Track(nil), l.Tracks...)})
		}
	})
	return
}

// RequesterOf is who asked for queue row i; empty for the DJ's own rows.
func (c *Controller) RequesterOf(i int) (by, name string) {
	c.withQ(func(q *Queue) { by, name = q.Tag(i) })
	return
}

// DropRequests empties by's lane (the row already fed ahead stays); it
// returns the songs dropped.
func (c *Controller) DropRequests(by string) (n int) {
	c.withQ(func(*Queue) {
		for _, l := range c.mix.lanes {
			if l.By == by {
				n += len(l.Tracks)
				l.Tracks = nil
			}
		}
	})
	return
}

// ClearRequests drops every lane; it returns the songs dropped.
func (c *Controller) ClearRequests() (n int) {
	c.withQ(func(*Queue) { n = c.mix.clear() })
	return
}

// ended tells the track-end hook what just finished and who asked for it.
func (c *Controller) ended(played time.Duration) {
	c.mu.Lock()
	t, has, fn, by, name := c.current, c.has && !c.reported, c.onEnd, c.curBy, c.curName
	c.reported = true
	c.mu.Unlock()
	if has && fn != nil {
		fn(t, played, by, name)
	}
}

// began records who asked for the track at the cursor and feeds the next
// request ahead of it.
func (c *Controller) began() {
	c.withQ(func(q *Queue) {
		by, name := q.Tag(q.idx)
		c.mu.Lock()
		c.curBy, c.curName, c.reported = by, name, false
		c.mu.Unlock()
		c.mix.feed(q)
	})
	c.mu.Lock()
	fn, t, by, name := c.onStart, c.current, c.curBy, c.curName
	c.mu.Unlock()
	if fn != nil {
		fn(t, by, name)
	}
	c.changed()
}

// SetChanged is told after any change to the queue, the lanes or the
// current track, outside the controller's locks.
func (c *Controller) SetChanged(fn func()) {
	c.mu.Lock()
	c.onChange = fn
	c.mu.Unlock()
}

func (c *Controller) changed() {
	c.mu.Lock()
	fn := c.onChange
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Snapshot is everything needed to put the queue back after a restart.
type Snapshot struct {
	Tracks   []library.Track
	Tags     [][2]string // by, name per row; empty for the DJ's own rows
	Index    int
	Position time.Duration
	Paused   bool
	Lanes    []Lane
}

func (c *Controller) Snapshot() Snapshot {
	var s Snapshot
	c.withQ(func(q *Queue) {
		s.Tracks = append([]library.Track(nil), q.Tracks()...)
		s.Tags = make([][2]string, len(s.Tracks))
		for i := range s.Tracks {
			s.Tags[i][0], s.Tags[i][1] = q.Tag(i)
		}
		s.Index = q.Index()
		for _, l := range c.mix.lanes {
			s.Lanes = append(s.Lanes, Lane{By: l.By, Name: l.Name, Tracks: append([]library.Track(nil), l.Tracks...)})
		}
	})
	c.mu.Lock()
	has := c.has
	c.mu.Unlock()
	if has {
		s.Position = c.eng.Position()
		s.Paused = !c.eng.Playing()
	}
	return s
}

// Restore replaces the queue, its requesters and the lanes with s. With
// play set it starts s.Index at s.Position (paused if s.Paused); otherwise
// the queue is loaded and nothing plays until Jump or a request.
func (c *Controller) Restore(ctx context.Context, s Snapshot, play bool) error {
	c.discardPrefetch()
	c.withQ(func(q *Queue) {
		q.Replace(s.Tracks, max(s.Index, 0))
		for i := range q.tags {
			if i < len(s.Tags) {
				q.tags[i] = tag{s.Tags[i][0], s.Tags[i][1]}
			}
		}
		c.mix.lanes, c.mix.fedPos, c.mix.fedBy = nil, -1, ""
		for _, l := range s.Lanes {
			c.mix.lanes = append(c.mix.lanes, &Lane{By: l.By, Name: l.Name, Tracks: append([]library.Track(nil), l.Tracks...)})
		}
		for i := q.idx + 1; i < len(q.tags); i++ { // the request already fed ahead of the cursor
			if q.tags[i].by != "" {
				c.mix.fedPos, c.mix.fedBy = i, q.tags[i].by
				break
			}
		}
	})
	defer c.changed()
	if !play || len(s.Tracks) == 0 {
		c.stopped()
		return nil
	}
	var t library.Track
	c.withQ(func(q *Queue) { t, _ = q.Current() })
	src, err := c.open(ctx, t)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.current, c.has, c.retried, c.reported = t, true, "", false
	c.mu.Unlock()
	c.eng.PlayAt(src, s.Position)
	if s.Paused {
		c.eng.Pause()
	}
	c.began()
	return nil
}

// SetTrackStart is told every track that becomes current and who asked
// for it, outside the controller's locks.
func (c *Controller) SetTrackStart(fn func(t library.Track, by, name string)) {
	c.mu.Lock()
	c.onStart = fn
	c.mu.Unlock()
}

func (c *Controller) Current() (library.Track, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current, c.has
}

func (c *Controller) withQ(f func(q *Queue)) {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	f(&c.q)
}

func (c *Controller) Tracks() (ts []library.Track) {
	c.withQ(func(q *Queue) { ts = append([]library.Track(nil), q.Tracks()...) })
	return
}

func (c *Controller) Index() (i int) {
	c.withQ(func(q *Queue) { i = q.Index() })
	return
}

func (c *Controller) Shuffle() (v bool) { c.withQ(func(q *Queue) { v = q.Shuffle }); return }
func (c *Controller) Repeat() (v bool)  { c.withQ(func(q *Queue) { v = q.Repeat }); return }
func (c *Controller) ToggleShuffle()    { c.withQ(func(q *Queue) { q.Shuffle = !q.Shuffle }) }
func (c *Controller) ToggleRepeat()     { c.withQ(func(q *Queue) { q.Repeat = !q.Repeat }) }

// advance moves the cursor to the next row. At the end of the queue it
// feeds a waiting request first, so a last row that fails or is skipped
// cannot strand the lanes: with songs waiting the radio never fills, and
// nothing else would start them.
func (c *Controller) advance() (ok bool) {
	c.withQ(func(q *Queue) {
		if q.Next() {
			ok = true
			return
		}
		if c.mix.feed(q) {
			q.Jump(c.mix.fedPos)
			ok = true
		}
	})
	return
}
func (c *Controller) queuePrev() (ok bool) { c.withQ(func(q *Queue) { ok = q.Prev() }); return }

func (c *Controller) open(ctx context.Context, t library.Track) (Source, error) {
	st, err := c.lib.Stream(ctx, t)
	if err != nil {
		return nil, err
	}
	hf, err := OpenHTTP(ctx, st.URL, st.Headers)
	if err != nil {
		return nil, err
	}
	src, err := NewSource(st.Codec, hf)
	if err != nil {
		hf.Close()
		return nil, err
	}
	return src, nil
}

func (c *Controller) stopped() {
	c.ended(c.eng.Position())
	c.eng.Stop()
	c.mu.Lock()
	c.has = false
	c.mu.Unlock()
	c.changed()
}

// start plays the queue's current track, trying twice before skipping
// forward. It gives up after one pass over the queue, so Repeat cannot turn
// a dead server into an endless loop.
func (c *Controller) start(ctx context.Context) error {
	c.ended(c.eng.Position())
	var tries, size int
	c.withQ(func(q *Queue) { size = len(q.Tracks()) })
	for {
		var t library.Track
		var ok bool
		c.withQ(func(q *Queue) { t, ok = q.Current() })
		if !ok {
			c.stopped()
			return nil
		}
		tries++
		if tries > size {
			c.stopped()
			return fmt.Errorf("nothing in the queue could be played")
		}
		src := c.takePrefetched(t.ID)
		var err error
		for attempt := 0; src == nil && attempt < 2; attempt++ {
			src, err = c.open(ctx, t)
		}
		if src != nil {
			c.mu.Lock()
			c.current, c.has, c.retried = t, true, ""
			c.mu.Unlock()
			c.eng.Play(src)
			c.began()
			return nil
		}
		log.Printf("skip %s (%s): %v", t.Title, t.ID, err)
		c.notify(fmt.Sprintf("Skipped %s: %v", t.Title, err))
		if !c.advance() {
			c.stopped()
			return err
		}
	}
}

// takePrefetched returns the engine's queued source if it is for track id,
// and discards it otherwise.
func (c *Controller) takePrefetched(id string) Source {
	c.mu.Lock()
	queued := c.nextID
	c.nextID = ""
	c.mu.Unlock()
	src := c.eng.TakeNext()
	if src == nil {
		return nil
	}
	if queued != id {
		src.Close()
		return nil
	}
	return src
}

func (c *Controller) PlayTracks(ctx context.Context, ts []library.Track, start int) error {
	c.withQ(func(q *Queue) {
		q.Replace(ts, start)
		c.mix.fedPos, c.mix.fedBy = -1, "" // the fed row went with the old list; lanes stay
	})
	return c.start(ctx)
}

func (c *Controller) Enqueue(ts ...library.Track) {
	c.withQ(func(q *Queue) { q.Append(ts...) })
	c.changed()
}

// EnqueueAndPlay appends ts and, when nothing is playing, starts the first
// of them: what someone typing /play into a silent room expects.
func (c *Controller) EnqueueAndPlay(ctx context.Context, ts []library.Track) error {
	if len(ts) == 0 {
		return nil
	}
	var first int
	var idle bool
	c.withQ(func(q *Queue) {
		first = len(q.Tracks())
		q.Append(ts...)
		c.mu.Lock()
		idle = !c.has
		c.mu.Unlock()
		if idle {
			q.Jump(first)
		}
	})
	defer c.changed()
	if !idle {
		return nil
	}
	return c.start(context.WithoutCancel(ctx))
}

// Clear empties the queue and every request lane and stops playback. It
// returns how many requested songs were dropped.
func (c *Controller) Clear() (requests int) {
	c.withQ(func(q *Queue) {
		requests = c.mix.clear()
		q.Clear()
	})
	c.discardPrefetch()
	c.stopped() // reports the change
	return requests
}

// Remove drops the track at i from the queue. Removing the playing track
// moves playback to the one that followed it, or stops when it was last.
// A prefetched copy of the removed track is discarded so the gapless
// handover cannot play it.
func (c *Controller) Remove(ctx context.Context, i int) error {
	var r removal
	c.withQ(func(q *Queue) { r = c.removeRow(q, i) })
	return c.afterRemove(ctx, r)
}

// removal is what removeRow did, for afterRemove to finish outside the lock.
type removal struct {
	track             library.Track
	ok, current, last bool
}

func (c *Controller) removeRow(q *Queue, i int) removal {
	if i < 0 || i >= len(q.Tracks()) {
		return removal{}
	}
	r := removal{track: q.Tracks()[i], ok: true}
	r.current, r.last = q.Remove(i)
	c.mix.removed(i)
	return r
}

func (c *Controller) afterRemove(ctx context.Context, r removal) error {
	if !r.ok {
		return nil
	}
	defer c.changed()
	if moved, err := c.forgetPrefetch(ctx, r.track.ID, r.current); moved {
		return err
	}
	switch {
	case r.current && r.last:
		c.stopped()
		return nil
	case r.current:
		return c.start(ctx)
	}
	return nil
}

// forgetPrefetch drops a prefetched copy of track id so the gapless
// handover cannot play it; restarting means the playing track goes too.
// Once the decoder has read into the prefetch the playing track has under
// half a second left, so it moves on to the queue's next row at once
// (moved): halting the decoder there would leave nothing playing.
func (c *Controller) forgetPrefetch(ctx context.Context, id string, restarting bool) (moved bool, err error) {
	c.mu.Lock()
	prefetched := id != "" && c.nextID == id
	c.mu.Unlock()
	switch {
	case !prefetched:
		return false, nil
	case restarting:
		c.discardPrefetch()
		return false, nil
	case c.dropPrefetch():
		return false, nil
	}
	return true, c.Next(ctx)
}

// dropPrefetch forgets a prefetched next track without disturbing the
// playing one. It fails, leaving the prefetch in place, once the decoder
// has already started on it.
func (c *Controller) dropPrefetch() bool {
	if !c.eng.DropNext() {
		return false
	}
	c.mu.Lock()
	c.nextID, c.nextTrack = "", library.Track{}
	c.mu.Unlock()
	return true
}

// discardPrefetch closes whatever source is queued in the engine.
func (c *Controller) discardPrefetch() {
	if src := c.takePrefetched(""); src != nil {
		src.Close()
	}
}

func (c *Controller) Next(ctx context.Context) error {
	if !c.advance() {
		c.stopped()
		return nil
	}
	return c.start(ctx)
}

func (c *Controller) Prev(ctx context.Context) error {
	c.mu.Lock()
	again := !c.restarted.IsZero() && time.Since(c.restarted) < backWindow
	c.mu.Unlock()
	if !again && c.eng.Position() > restartAfter {
		c.eng.Seek(0)
		c.mu.Lock()
		c.restarted = time.Now()
		c.mu.Unlock()
		return nil
	}
	if !c.queuePrev() {
		c.eng.Seek(0)
		return nil
	}
	c.mu.Lock()
	c.restarted = time.Time{}
	c.mu.Unlock()
	return c.start(ctx)
}

func (c *Controller) Jump(ctx context.Context, i int) error {
	var ok bool
	c.withQ(func(q *Queue) { ok = q.Jump(i) })
	if !ok {
		return nil
	}
	return c.start(ctx)
}

func (c *Controller) TogglePause() {
	if c.eng.Playing() {
		c.eng.Pause()
	} else {
		c.eng.Resume()
	}
}

func (c *Controller) SeekBy(delta time.Duration) {
	c.eng.Seek(c.eng.Position() + delta)
}

// Run advances the queue when a track ends and prefetches the next track
// shortly before. It returns when ctx is cancelled.
func (c *Controller) Run(ctx context.Context) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.eng.Handover():
			c.onHandover()
		case <-c.eng.Done():
			if err := c.eng.Err(); err != nil && c.recover(ctx, err) {
				continue
			}
			if !c.advance() {
				c.stopped()
				continue
			}
			if err := c.start(ctx); err != nil {
				log.Printf("advance: %v", err)
			}
		case <-tick.C:
			c.maybePrefetch(ctx)
		}
	}
}

// recover handles a track that ended on an error: the stream is reopened
// once from where it stopped; a second failure skips the track with a notice.
// It reports whether playback resumed.
func (c *Controller) recover(ctx context.Context, cause error) bool {
	t, has := c.Current()
	if !has {
		return false
	}
	c.mu.Lock()
	already := c.retried == t.ID
	c.retried = t.ID
	c.mu.Unlock()
	pos := c.eng.Position()
	log.Printf("track %s (%s) failed at %v: %v", t.Title, t.ID, pos, cause)
	if !already {
		if src, err := c.open(ctx, t); err == nil {
			c.eng.PlayAt(src, pos)
			return true
		} else {
			log.Printf("reopen %s: %v", t.ID, err)
		}
	}
	c.notify(fmt.Sprintf("Skipped %s: %v", t.Title, cause))
	return false
}

// onHandover runs when the engine has moved on to the queued source: the
// queue cursor follows, and the deck shows the new track.
func (c *Controller) onHandover() {
	c.mu.Lock()
	left := c.current
	c.mu.Unlock()
	c.ended(left.Duration) // a handover means the track played out
	c.mu.Lock()
	t := c.nextTrack
	c.current, c.has, c.retried, c.nextID = t, true, "", ""
	c.mu.Unlock()
	c.withQ(func(q *Queue) {
		if peek := peekQueue(q); peek != nil && peek.ID == t.ID {
			q.Next()
			return
		}
		for i, tr := range q.Tracks() { // the order changed since the prefetch
			if tr.ID == t.ID {
				q.Jump(i)
				return
			}
		}
	})
	c.began()
}

// maybePrefetch opens the next track's stream shortly before the current one
// ends and queues it in the engine for a gapless handover.
func (c *Controller) maybePrefetch(ctx context.Context) {
	l := c.eng.Length()
	if l == 0 || l-c.eng.Position() > prefetchAhead {
		return
	}
	if c.eng.PeekNext() != nil {
		return
	}
	var next *library.Track
	c.withQ(func(q *Queue) { next = peekQueue(q) })
	if next == nil {
		return
	}
	src, err := c.open(ctx, *next)
	if err != nil {
		log.Printf("prefetch %s: %v", next.ID, err)
		return
	}
	// The queue may have changed while the stream opened; a song moved or
	// removed meanwhile must not slip in through the handover.
	var still bool
	c.withQ(func(q *Queue) {
		if p := peekQueue(q); p != nil && p.ID == next.ID {
			still = true
			c.mu.Lock()
			c.nextID, c.nextTrack = next.ID, *next
			c.mu.Unlock()
		}
	})
	if !still {
		src.Close()
		return
	}
	c.eng.SetNext(src)
}

// peekQueue returns the track Next() would move to, without moving. It builds
// the shuffle order first so the peek and the real Next agree.
func peekQueue(real *Queue) *library.Track {
	real.ensureOrder()
	q := *real
	if !q.Next() {
		return nil
	}
	t, _ := q.Current()
	return &t
}
