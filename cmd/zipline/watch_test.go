package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// watchLinks asks the server for a download's watch links, as the window does.
func watchLinks(t *testing.T, h http.Handler, id string) (files []WatchFile, errWord string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"id": id})
	req := httptest.NewRequest("POST", "http://127.0.0.1/api/watch", bytes.NewReader(b))
	req.Header.Set("X-Token", "t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var res struct {
		Files []WatchFile `json:"files"`
		Error string      `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("/api/watch: %d %s", rec.Code, rec.Body)
	}
	return res.Files, res.Error
}

// A player reading far ahead of the connections gets that part soon, not when the connections
// reach it, and gets the right bytes; the download still finishes whole.
func TestWatchHTTPWhileDownloading(t *testing.T) {
	data := make([]byte, 32<<20)
	rand.Read(data)
	srv := testServer(data, 1<<20, true) // 1 MB/s per connection
	defer srv.Close()
	m := newTestManager(t)
	m.settings.Conns = 2
	d := m.Add(AddReq{URL: srv.URL + "/movie.mp4", Name: "movie.mp4", Start: true})
	for dl := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		d.mu.Lock()
		n := len(d.Segments)
		d.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(dl) {
			t.Fatal("the download didn't start its connections")
		}
	}

	app := httptest.NewServer((&Server{m: m, token: "t"}).routes())
	defer app.Close()
	files, word := watchLinks(t, app.Config.Handler, d.ID)
	if word != "" || len(files) != 1 || files[0].Size != int64(len(data)) {
		t.Fatalf("watch links: %v %q", files, word)
	}

	// 28 MB in: the connections at 0 and 16 MB would take about 12 s to get there
	from, to := int64(28<<20), int64(28<<20)+300<<10-1
	req, _ := http.NewRequest("GET", app.URL+files[0].URL, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	t0 := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	el := time.Since(t0)
	if err != nil || resp.StatusCode != 206 {
		t.Fatalf("read: %v %d", err, resp.StatusCode)
	}
	if !bytes.Equal(got, data[from:to+1]) {
		t.Fatal("the player got the wrong bytes")
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("Content-Type %q", ct)
	}
	t.Logf("300 KB at 28 MB in %v (download at %d of %d)", el, atomic.LoadInt64(&d.done), len(data))
	if el > 7*time.Second {
		t.Fatalf("the part a player waits for came after %v: the download didn't turn to it", el)
	}
	waitFor(t, m, d, StCompleted, 60*time.Second)

	// finished: the same link plays the file itself
	resp, err = http.Get(app.URL + files[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	all, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(all, data) {
		t.Fatal("the finished file read through the link differs")
	}
}

// Links only work signed, and only media files are served.
func TestWatchLinksAreSignedAndMediaOnly(t *testing.T) {
	m := newTestManager(t)
	h := (&Server{m: m, token: "t"}).routes()
	m.mu.Lock()
	vid := &Download{ID: "v1", FileName: "a.mkv", Dir: t.TempDir(), Size: 10, Status: StPaused}
	doc := &Download{ID: "d1", FileName: "page.html", Dir: t.TempDir(), Size: 10, Status: StPaused}
	for _, d := range []*Download{vid, doc} {
		m.list = append(m.list, d)
		m.byID[d.ID] = d
	}
	m.mu.Unlock()

	if _, w := watchLinks(t, h, "d1"); w != "notMedia" {
		t.Fatalf("a web page offered for watching: %q", w)
	}
	files, w := watchLinks(t, h, "v1")
	if w != "" || len(files) != 1 {
		t.Fatalf("%v %q", files, w)
	}
	get := func(u string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("HEAD", "http://127.0.0.1"+u, nil))
		return rec.Code
	}
	forged := strings.Replace(files[0].URL, watchSig("v1", 0), watchSig("v1", 1), 1)
	if c := get(forged); c != 403 {
		t.Fatalf("a link with another file's signature: %d", c)
	}
	if c := get("/watch/d1/0/" + watchSig("d1", 0) + "/page.html"); c != 404 {
		t.Fatalf("a signed link to a web page: %d", c)
	}
	if c := get("/api/watch"); c != 401 {
		t.Fatalf("/api/watch without a session: %d", c)
	}
}

// A player's position splits the segment it falls in when no connection is near, and that part
// is the next one a connection takes.
func TestWatchSplitsTheSegment(t *testing.T) {
	d := &Download{Segments: []*Segment{{Start: 0, End: 99 << 20, Pos: 1 << 20, active: true}}}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.watchFrom(3 << 20) {
		t.Fatal("split for a position its connection reaches soon")
	}
	if !d.watchFrom(50 << 20) {
		t.Fatal("no new segment for a player far ahead")
	}
	if len(d.Segments) != 2 || d.Segments[0].End != 50<<20-1 || d.Segments[1].Start != 50<<20 {
		t.Fatalf("segments: %+v %+v", d.Segments[0], d.Segments[1])
	}
	d.Segments = append(d.Segments, &Segment{Start: 100 << 20, End: 200 << 20, Pos: 100 << 20})
	if s := d.nextSegment(); s == nil || s.Start != 50<<20 {
		t.Fatalf("next segment %+v, want the player's", s)
	}
	d.mu.Unlock()
	defer d.mu.Lock()
	if d.readyAt(1<<20, 10) != 0 || d.readyAt(0, 1<<20) != 1<<20 || d.readyAt(512<<10, 1<<20) != 512<<10 {
		t.Fatal("readyAt is off")
	}
}

// Pieces a player is about to read come first and in order, ahead of first-and-last pieces; a
// slow block of one is asked of a second peer.
func TestPickerWatchFirst(t *testing.T) {
	tr, _ := pickTorrent(t, 40)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	on := true
	tr.setPick(nil, nil, &on)
	r := &watchReader{}
	tr.setWatch(r, 20, 23)
	p := fakePeer(tr, 1)
	var got []int
	for len(got) < 5 {
		i, _ := next(tr, p)
		got = append(got, i)
	}
	if fmt.Sprint(got[:4]) != "[20 21 22 23]" || got[4] == 24 {
		t.Fatalf("picks %v: want the player's pieces in order, then first and last", got)
	}
	// piece 20's only block was asked of p a while ago: another peer is asked too
	p.pending[blockKey{20, 0}] = time.Now().Add(-3 * time.Second)
	q := fakePeer(tr, 2)
	if i, _ := next(tr, q); i != 20 {
		t.Fatalf("second peer got piece %d, want the slow piece 20", i)
	}
	// the player went away: back to the usual order
	delete(tr.watch, r)
	if tr.pprio(30) == prioWatch {
		t.Fatal("still watching")
	}

	// what a player can read: whole pieces had from its position on
	src := &watchSrc{mi: tr.mi, size: tr.mi.Total}
	have := newBitfield(tr.mi.NumPieces())
	have.set(0)
	have.set(1)
	pl := tr.mi.PieceLen
	if g := src.piecesReady(have, 10, 3*pl); g != 2*pl-10 {
		t.Fatalf("ready %d, want %d", g, 2*pl-10)
	}
	if g := src.piecesReady(have, 2*pl, 10); g != 0 {
		t.Fatalf("ready %d in a missing piece", g)
	}
}

// The player's bar: which parts of the file are downloaded.
func TestWatchStateParts(t *testing.T) {
	m := newTestManager(t)
	size := int64(watchParts * 1000)
	d := &Download{ID: "v2", FileName: "b.mp4", Dir: t.TempDir(), Size: size, Status: StPaused, Segments: []*Segment{
		{Start: 0, End: size/2 - 1, Pos: size / 4},          // the first quarter
		{Start: size / 2, End: size - 1, Pos: size/2 + 500}, // half of one part
	}}
	m.mu.Lock()
	m.list = append(m.list, d)
	m.byID[d.ID] = d
	m.mu.Unlock()
	st, err := m.watchState("v2", 0)
	if err != nil {
		t.Fatal(err)
	}
	q := watchParts / 4
	if st.Parts[0] != 100 || st.Parts[q-1] != 100 || st.Parts[q] != 0 || st.Parts[watchParts/2] != 50 || st.Parts[watchParts-1] != 0 || st.Wait {
		t.Fatalf("parts %v…, wait %v", st.Parts[:4], st.Wait)
	}
	m.mu.Lock()
	d.Status = StCompleted
	m.mu.Unlock()
	if st, _ = m.watchState("v2", 0); st.Parts[watchParts-1] != 100 {
		t.Fatal("a finished file isn't all downloaded")
	}
}

// Watch opens the player's own window, signed in and sent on to the player, and a sign-in link
// can't be made to go anywhere else.
func TestWatchOpensItsOwnWindow(t *testing.T) {
	m := newTestManager(t)
	s := &Server{m: m, token: "t"}
	h := s.routes()
	m.mu.Lock()
	d := &Download{ID: "v3", FileName: "c.webm", Dir: t.TempDir(), Size: 10, Status: StCompleted}
	m.list = append(m.list, d)
	m.byID[d.ID] = d
	m.mu.Unlock()
	var opened string
	was := openPlayer
	openPlayer = func(u string) { opened = u }
	defer func() { openPlayer = was }()

	b, _ := json.Marshal(map[string]any{"id": "v3"})
	req := httptest.NewRequest("POST", "http://127.0.0.1/api/watch/open", bytes.NewReader(b))
	req.Header.Set("X-Token", "t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(opened, "/login?c=") || !strings.Contains(opened, "to=%2F%3Fplayer%3Dv3") {
		t.Fatalf("%d %s, opened %q", rec.Code, rec.Body, opened)
	}
	u := strings.TrimPrefix(opened, appURL[:len(appURL)-1])
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1"+u, nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?player=v3" {
		t.Fatalf("sign-in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	for _, to := range []string{"//evil.example/", "https://evil.example/", "/?player=v3&x=1", "/settings"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1/login?to="+url.QueryEscape(to), nil)
		if got := loginTo(r); got != "/" {
			t.Errorf("sign-in sent on to %q for %q", got, to)
		}
	}
}
