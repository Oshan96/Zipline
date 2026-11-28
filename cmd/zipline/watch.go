package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Watching a video (or listening to music) while it downloads. The window's player, or any other
// player given the link, reads the file through /watch/…: a read of a part that isn't on disk yet
// waits for it, and tells the download where the player is, so that part comes next. A torrent
// fetches the pieces just ahead of the player first, in order (tpick.go); a download over HTTP
// turns one of its connections to where the player reads (engine.go). Only plain files and
// torrents can be watched: a video stream's pieces only become a file at the end.

const (
	watchAhead    = 16 << 20         // torrent: this much from where a player reads comes before anything else
	watchGap      = 4 << 20          // HTTP: a connection this close behind where a player reads gets there soon enough
	watchHold     = 15 * time.Second // HTTP: how long a player's position leads the connections after its last read
	watchExtra    = 2                // HTTP: connections a player may add beyond what the download chose
	watchPoll     = 150 * time.Millisecond
	watchDupAfter = 2 * time.Second // torrent: a block for a waiting player asked of a second peer after this long
	watchTell     = 1 << 20         // a reader tells the download where it is again after moving this far
)

var errWatchGone = errors.New("the download was removed or can't be played")

// mediaTypes are the files Zipline plays, by extension. Nothing else is served: a page or
// script served from Zipline's own address could act as the window.
var mediaTypes = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mkv": "video/x-matroska", ".webm": "video/webm",
	".mov": "video/quicktime", ".avi": "video/x-msvideo", ".ts": "video/mp2t", ".m2ts": "video/mp2t",
	".mts": "video/mp2t", ".mpg": "video/mpeg", ".mpeg": "video/mpeg", ".wmv": "video/x-ms-wmv",
	".flv": "video/x-flv", ".3gp": "video/3gpp", ".ogv": "video/ogg",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".m4b": "audio/mp4", ".aac": "audio/aac",
	".flac": "audio/flac", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
	".wav": "audio/wav", ".mka": "audio/x-matroska", ".wma": "audio/x-ms-wma",
}

func mediaType(name string) string { return mediaTypes[strings.ToLower(filepath.Ext(name))] }

// WatchFile is a file of a download that can be played.
type WatchFile struct {
	File int    `json:"file"` // a torrent's file number (0 for other downloads)
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url,omitempty"`
}

// watchFiles lists a download's files that can be played; the error is a word for the window.
func (m *Manager) watchFiles(id string) ([]WatchFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.byID[id]
	if d == nil {
		return nil, errors.New("gone")
	}
	var out []WatchFile
	switch {
	case d.Kind == "torrent" && d.Torrent != nil:
		ih, ok := d.Torrent.hash()
		var mi *Metainfo
		if ok && d.Torrent.HasMeta {
			mi = m.loadTorrent(ih)
		}
		if mi == nil {
			return nil, errors.New("noList")
		}
		for i, f := range mi.Files {
			if f.Pad || f.Length == 0 || i < len(d.Torrent.Skip) && d.Torrent.Skip[i] || mediaType(f.Path[len(f.Path)-1]) == "" {
				continue
			}
			out = append(out, WatchFile{File: i, Name: path.Join(f.Path...), Size: f.Length})
		}
	case d.Kind != "" || len(d.Split) > 0:
		return nil, errors.New("kind")
	case mediaType(d.FileName) == "":
	case d.Size <= 0:
		return nil, errors.New("noSize")
	default:
		out = append(out, WatchFile{Name: d.FileName, Size: d.Size})
	}
	if len(out) == 0 {
		return nil, errors.New("notMedia")
	}
	return out, nil
}

// watchStart starts a download someone wants to watch, unless it runs or is done already.
func (m *Manager) watchStart(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.byID[id]; d != nil && !d.running && d.Status != StCompleted {
		if d.Status == StQueued {
			d.Status = StPaused
		}
		m.startByHand(d)
	}
}

// ---------------------------------------------------------------- what a player reads

// watchSrc is one file of a download, as a player reads it.
type watchSrc struct {
	m    *Manager
	id   string
	file int
	name string
	size int64
	mi   *Metainfo // a torrent's (nil for other downloads)
	foff int64     // a torrent: where the file starts in its data
}

func (m *Manager) watchSource(id string, file int) (*watchSrc, error) {
	files, err := m.watchFiles(id)
	if err != nil {
		return nil, errWatchGone
	}
	for _, f := range files {
		if f.File != file {
			continue
		}
		s := &watchSrc{m: m, id: id, file: file, name: f.Name, size: f.Size}
		m.mu.Lock()
		if d := m.byID[id]; d != nil && d.Torrent != nil {
			if ih, ok := d.Torrent.hash(); ok {
				s.mi = m.loadTorrent(ih)
			}
			if s.mi == nil || file >= len(s.mi.Files) {
				m.mu.Unlock()
				return nil, errWatchGone
			}
			s.foff = s.mi.Files[file].Offset
		}
		m.mu.Unlock()
		return s, nil
	}
	return nil, errWatchGone
}

// where is the file on disk now (a download's part file becomes the file when it finishes; a
// download can be moved).
func (s *watchSrc) where() (string, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	d := s.m.byID[s.id]
	if d == nil {
		return "", errWatchGone
	}
	if s.mi != nil {
		if d.Torrent == nil {
			return "", errWatchGone
		}
		skip := make([]bool, len(s.mi.Files))
		return newStorage(s.mi, d.Dir, skip, d.Torrent.InfoHash).filePath(s.file), nil
	}
	if d.Status == StCompleted {
		return d.path(), nil
	}
	return d.partPath(), nil
}

// ready says how much of [off, off+n) is on disk from off on (0: the byte at off isn't yet).
func (s *watchSrc) ready(off, n int64) (int64, error) {
	s.m.mu.Lock()
	d := s.m.byID[s.id]
	if d == nil {
		s.m.mu.Unlock()
		return 0, errWatchGone
	}
	if d.Status == StCompleted {
		s.m.mu.Unlock()
		return n, nil
	}
	if s.mi == nil {
		s.m.mu.Unlock()
		return d.readyAt(off, n), nil
	}
	t := s.m.torrents[s.id]
	var saved bitfield
	if t == nil && d.Torrent != nil {
		saved = bitfield(d.Torrent.Have)
	}
	s.m.mu.Unlock()
	if t == nil {
		return s.piecesReady(saved, off, n), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mi == nil || t.have == nil {
		return 0, nil
	}
	return s.piecesReady(t.have, off, n), nil
}

// piecesReady: how much of the file from off on is in pieces had, at most n.
func (s *watchSrc) piecesReady(have bitfield, off, n int64) int64 {
	pl := s.mi.PieceLen
	abs, end := s.foff+off, s.foff+off+n
	got := abs
	for p := abs / pl; got < end && have.has(int(p)); p++ {
		got = (p + 1) * pl
	}
	return min(got, end) - abs
}

// readyAt: how much of [off, off+n) of an HTTP download is in its part file. Caller holds m.mu.
func (d *Download) readyAt(off, n int64) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.Segments) == 0 { // one connection from the start (a server without ranges), or not begun
		return max(0, min(n, atomic.LoadInt64(&d.done)-off))
	}
	for _, s := range d.Segments {
		if off >= s.Start && off <= s.End {
			return max(0, min(n, s.Pos-off))
		}
	}
	return 0
}

// want tells the download a player reads at off.
func (s *watchSrc) want(r *watchReader, off int64) {
	s.m.mu.Lock()
	d := s.m.byID[s.id]
	t := s.m.torrents[s.id]
	s.m.mu.Unlock()
	if d == nil {
		return
	}
	if s.mi == nil {
		d.mu.Lock()
		kick := d.watchFrom(off)
		d.mu.Unlock()
		if kick {
			d.kickNow()
		}
		return
	}
	if t == nil {
		return
	}
	abs := s.foff + off
	end := min(abs+watchAhead, s.foff+s.size) - 1
	t.mu.Lock()
	t.setWatch(r, int(abs/s.mi.PieceLen), int(end/s.mi.PieceLen))
	t.mu.Unlock()
}

// done: a player stopped reading.
func (s *watchSrc) done(r *watchReader) {
	if s.mi == nil {
		return
	}
	s.m.mu.Lock()
	t := s.m.torrents[s.id]
	s.m.mu.Unlock()
	if t != nil {
		t.mu.Lock()
		delete(t.watch, r)
		t.mu.Unlock()
	}
}

// watchReader is one player's request: an io.ReadSeeker for http.ServeContent whose reads wait
// for the bytes to arrive.
type watchReader struct {
	ctx    context.Context
	src    *watchSrc
	pos    int64
	f      *os.File
	told   int64 // where the download was last told the player reads (-1: not yet)
	toldAt time.Time
	waitAt atomic.Int64 // where it waits for bytes to arrive (-1: it doesn't)
}

// watchers are the players reading now (the window's player says where one waits).
var watchers = struct {
	sync.Mutex
	m map[*watchReader]bool
}{m: map[*watchReader]bool{}}

func newWatchReader(ctx context.Context, src *watchSrc) *watchReader {
	r := &watchReader{ctx: ctx, src: src, told: -1}
	r.waitAt.Store(-1)
	watchers.Lock()
	watchers.m[r] = true
	watchers.Unlock()
	return r
}

func (r *watchReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += r.pos
	case io.SeekEnd:
		off += r.src.size
	}
	if off < 0 {
		return 0, errors.New("seek before the start")
	}
	r.pos = off
	return off, nil
}

func (r *watchReader) Read(p []byte) (int, error) {
	if r.pos >= r.src.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), r.src.size-r.pos)
	var tick *time.Ticker
	for {
		got, err := r.src.ready(r.pos, n)
		if err != nil {
			return 0, err
		}
		now := time.Now()
		if got == 0 || r.told < 0 || abs64(r.pos-r.told) >= watchTell || now.Sub(r.toldAt) >= time.Second {
			r.src.want(r, r.pos)
			r.told, r.toldAt = r.pos, now
		}
		if got > 0 {
			n = got
			r.waitAt.Store(-1)
			break
		}
		r.waitAt.Store(r.pos)
		if tick == nil {
			tick = time.NewTicker(watchPoll)
			defer tick.Stop()
		}
		select {
		case <-r.ctx.Done():
			r.waitAt.Store(-1)
			return 0, r.ctx.Err()
		case <-tick.C:
		}
	}
	k, err := r.readAt(p[:n])
	r.pos += int64(k)
	return k, err
}

// readAt reads at r.pos, opening the file again once if it went (a finished download's part
// file becomes the file).
func (r *watchReader) readAt(p []byte) (int, error) {
	for try := 0; ; try++ {
		if r.f == nil {
			fp, err := r.src.where()
			if err != nil {
				return 0, err
			}
			if r.f, err = openShared(fp); err != nil {
				if try == 0 {
					time.Sleep(50 * time.Millisecond) // (being renamed this moment)
					continue
				}
				return 0, err
			}
		}
		k, err := r.f.ReadAt(p, r.pos)
		if k == len(p) {
			return k, nil
		}
		if k > 0 {
			return k, nil
		}
		r.f.Close()
		r.f = nil
		if try > 0 {
			if err == nil || err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
	}
}

func (r *watchReader) Close() {
	watchers.Lock()
	delete(watchers.m, r)
	watchers.Unlock()
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
	r.src.done(r)
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// ---------------------------------------------------------------- what the window's player shows

const watchParts = 400 // the downloaded-parts bar's resolution

// WatchState is what the window's player shows: which parts of the file are downloaded, and how
// much a waiting player still needs before it can go on.
type WatchState struct {
	Parts []int `json:"parts"`          // per 1/watchParts of the file: percent downloaded
	Wait  bool  `json:"wait"`           // a player waits for bytes
	At    int64 `json:"at,omitempty"`   // …from here
	Need  int64 `json:"need,omitempty"` // …and this many must arrive first (a torrent's piece is checked whole)
	Rate  int64 `json:"rate,omitempty"` // HTTP: bytes a second of the connection that brings the player's part (0: not known)
}

func (m *Manager) watchState(id string, file int) (*WatchState, error) {
	s, err := m.watchSource(id, file)
	if err != nil {
		return nil, err
	}
	st := &WatchState{Parts: make([]int, watchParts)}
	st.At = -1
	watchers.Lock()
	for r := range watchers.m {
		if at := r.waitAt.Load(); at >= 0 && r.src.id == id && r.src.file == file && (st.At < 0 || at < st.At) {
			st.At = at
		}
	}
	watchers.Unlock()
	st.Wait = st.At >= 0
	if !st.Wait {
		st.At = 0
	}
	bytes := make([]int64, watchParts)
	add := func(a, b int64) { // [a, b) of the file is downloaded
		a, b = max(a, 0), min(b, s.size)
		for a < b {
			i := min(a*watchParts/s.size, watchParts-1)
			end := min(b, (i+1)*s.size/watchParts)
			if end <= a { // (rounding at a part's edge)
				end = min(b, a+1)
			}
			bytes[i] += end - a
			a = end
		}
	}
	m.mu.Lock()
	d := m.byID[id]
	if d == nil {
		m.mu.Unlock()
		return nil, errWatchGone
	}
	switch {
	case d.Status == StCompleted:
		m.mu.Unlock()
		add(0, s.size)
	case s.mi == nil:
		d.mu.Lock()
		if len(d.Segments) == 0 {
			add(0, atomic.LoadInt64(&d.done))
		}
		now := time.Now()
		for _, sg := range d.Segments {
			add(sg.Start, min(sg.Pos, sg.End+1))
			if at := st.At; st.Wait && sg.active && at >= sg.Start && at <= sg.End {
				_, rate := sg.eta(now)
				st.Rate = int64(rate)
			}
		}
		d.mu.Unlock()
		m.mu.Unlock()
	default:
		t := m.torrents[id]
		var have bitfield
		if t == nil && d.Torrent != nil {
			have = bitfield(d.Torrent.Have)
		}
		m.mu.Unlock()
		pl := s.mi.PieceLen
		first, last := s.foff/pl, (s.foff+s.size-1)/pl
		if t != nil {
			t.mu.Lock()
			have = t.have.clone()
			if st.Wait {
				p := int((s.foff + st.At) / pl)
				st.Need = s.mi.PieceSize(p) - (s.foff+st.At)%pl
				if ps := t.pieces[p]; ps != nil {
					st.Need = max(0, s.mi.PieceSize(p)-int64(ps.got)*blockSize)
				}
			}
			t.mu.Unlock()
		}
		for p := first; p <= last; p++ {
			if have.has(int(p)) {
				add(p*pl-s.foff, (p+1)*pl-s.foff)
			}
		}
	}
	for i, n := range bytes {
		part := (int64(i+1)*s.size)/watchParts - int64(i)*s.size/watchParts
		if part > 0 {
			st.Parts[i] = int(min(100, n*100/part))
		}
	}
	return st, nil
}

func (s *Server) watchStateH(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		File int    `json:"file"`
	}
	if readJSON(r, &req) != nil || req.ID == "" {
		http.Error(w, "bad request", 400)
		return
	}
	st, err := s.m.watchState(req.ID, req.File)
	if err != nil {
		writeJSON(w, map[string]any{"error": "gone"})
		return
	}
	writeJSON(w, st)
}

// ---------------------------------------------------------------- the player's own window

// The player opens in a browser window of its own (like Zipline's window), so it can go anywhere
// on the screen and the picture fills it. It signs in with a one-time code like any window, and
// the sign-in sends it on to /?player=<id> (loginTo).

var playerTo = regexp.MustCompile(`^/\?player=[0-9A-Za-z_-]{1,64}$`)

// loginTo is where a window goes once it's signed in: the player's page when its sign-in link
// asked for it (and nothing else: no other address can be slipped in), else the app.
func loginTo(r *http.Request) string {
	if to := r.URL.Query().Get("to"); playerTo.MatchString(to) {
		return to
	}
	return "/"
}

// openPlayer opens the player's window (tests catch it instead).
var openPlayer = func(u string) { go openWindowSized(u, "1040,640") }

// watchOpenH opens the player for a download in its own window, starting the download.
func (s *Server) watchOpenH(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if readJSON(r, &req) != nil || req.ID == "" || !playerTo.MatchString("/?player="+req.ID) {
		http.Error(w, "bad request", 400)
		return
	}
	if _, err := s.m.watchFiles(req.ID); err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	s.m.watchStart(req.ID)
	openPlayer(s.loginURL() + "&to=" + url.QueryEscape("/?player="+req.ID))
	writeJSON(w, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- torrents

// watchSpot is the run of pieces a player is about to read.
type watchSpot struct{ from, to int }

// setWatch notes where a player reads and asks peers for those pieces at once. Caller holds t.mu.
func (t *torrent) setWatch(r *watchReader, from, to int) {
	if t.mi == nil {
		return
	}
	if old, ok := t.watch[r]; ok && old.from == from && old.to == to {
		return
	}
	if t.watch == nil {
		t.watch = map[*watchReader]watchSpot{}
	}
	t.watch[r] = watchSpot{from, to}
	if t.prio == nil {
		return
	}
	for _, p := range t.peers {
		t.fillRequests(p)
	}
}

// watchDup picks a block for a waiting player that another peer was asked for a while ago and
// hasn't sent: the earliest started piece a player waits for whose blocks are all asked for.
// Caller holds t.mu.
func (t *torrent) watchDup(p *tpeer) (blockKey, bool) {
	if len(t.watch) == 0 {
		return blockKey{}, false
	}
	best := -1
	for i, ps := range t.pieces {
		if ps.checking || ps.web || ps.free > 0 || !p.have.has(i) || t.pprio(i) != prioWatch {
			continue
		}
		if best < 0 || i < best {
			best = i
		}
	}
	if best < 0 {
		return blockKey{}, false
	}
	ps, now := t.pieces[best], time.Now()
	for b, st := range ps.blocks {
		k := blockKey{best, b * blockSize}
		if _, mine := p.pending[k]; st != 1 || ps.asked[b] >= 2 || mine {
			continue
		}
		asked := time.Time{}
		for _, o := range t.peers {
			if at, ok := o.pending[k]; ok && (asked.IsZero() || at.Before(asked)) {
				asked = at
			}
		}
		if asked.IsZero() || now.Sub(asked) >= watchDupAfter {
			return k, true
		}
	}
	return blockKey{}, false
}

// ---------------------------------------------------------------- HTTP downloads

// watchFrom notes where a player reads. When no connection is about to get there, the part from
// there on becomes a segment of its own, which the next connection takes; true asks for one.
// Caller holds d.mu.
func (d *Download) watchFrom(off int64) bool {
	d.watchAt, d.watching, d.watchTill = off, true, time.Now().Add(watchHold)
	for _, s := range d.Segments {
		if off < s.Start || off > s.End {
			continue
		}
		switch {
		case s.Pos > off: // there already
			return false
		case off-s.Pos <= watchGap:
			return !s.active
		}
		ns := &Segment{Start: off, End: s.End, Pos: off}
		s.End = off - 1
		d.Segments = append(d.Segments, ns)
		return true
	}
	return false
}

// watchSegment is the segment a player waits for, when no connection works on it. Caller holds d.mu.
func (d *Download) watchSegment() *Segment {
	if !d.watching {
		return nil
	}
	if time.Now().After(d.watchTill) {
		d.watching = false
		return nil
	}
	var best *Segment
	for _, s := range d.Segments {
		if s.active || s.Pos > s.End || s.End < d.watchAt || s.Pos > d.watchAt+watchAhead {
			continue
		}
		if best == nil || s.Start < best.Start {
			best = s
		}
	}
	return best
}

var errWatchTurn = errors.New("turned to the part a player waits for")

// turnToWatch: when a player waits for a segment no connection works on, the connection working
// on seg leaves it (for another connection later) and takes the player's, unless seg is the one
// that brings the player its next bytes. Caller holds d.mu.
func (d *Download) turnToWatch(seg *Segment) bool {
	if d.watchHand != nil || seg.End >= d.watchAt && seg.Pos <= d.watchAt+watchAhead {
		return false
	}
	ws := d.watchSegment()
	if ws == nil {
		return false
	}
	seg.active = false
	ws.active = true
	d.watchHand = ws
	return true
}

// kickChan is the channel runWorkers listens on for a player's request.
func (d *Download) kickChan() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.kick == nil {
		d.kick = make(chan struct{}, 1)
	}
	return d.kick
}

func (d *Download) kickNow() {
	select {
	case d.kickChan() <- struct{}{}:
	default:
	}
}

// ---------------------------------------------------------------- the server

var watchKey = sync.OnceValue(func() []byte {
	k := make([]byte, 32)
	rand.Read(k)
	return k
})

// watchSig signs a watch link: it works until Zipline quits, for any player on this computer.
func watchSig(id string, file int) string {
	h := hmac.New(sha256.New, watchKey())
	h.Write([]byte("watch\x00" + id + "\x00" + strconv.Itoa(file)))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func watchURL(id string, f WatchFile) string {
	return "/watch/" + url.PathEscape(id) + "/" + strconv.Itoa(f.File) + "/" + watchSig(id, f.File) + "/" + url.PathEscape(path.Base(f.Name))
}

// watchH lists a download's files that can be played, with their links, and starts it
// (start: true) when it isn't running.
func (s *Server) watchH(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Start bool   `json:"start"`
	}
	if readJSON(r, &req) != nil || req.ID == "" {
		http.Error(w, "bad request", 400)
		return
	}
	files, err := s.m.watchFiles(req.ID)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	for i := range files {
		files[i].URL = watchURL(req.ID, files[i])
	}
	if req.Start {
		s.m.watchStart(req.ID)
	}
	writeJSON(w, map[string]any{"files": files})
}

// watchServe serves /watch/<id>/<file>/<sig>/<name> to a player.
func (s *Server) watchServe(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/watch/"), "/", 4)
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	file, err := strconv.Atoi(parts[1])
	if err != nil || file < 0 || !hmac.Equal([]byte(parts[2]), []byte(watchSig(id, file))) {
		http.Error(w, "forbidden", 403)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		http.Error(w, "method not allowed", 405)
		return
	}
	src, err := s.m.watchSource(id, file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", mediaType(src.name))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	rd := newWatchReader(r.Context(), src)
	defer rd.Close()
	http.ServeContent(w, r, "", time.Time{}, rd)
}
