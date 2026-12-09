package rpc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"minimalharness/internal/fileguard"
	"minimalharness/internal/session"
)

type replayListingReads struct {
	bytes int64
}

func (r *replayListingReads) readAll(src io.Reader) ([]byte, error) {
	data, err := io.ReadAll(src)
	r.bytes += int64(len(data))
	return data, err
}

func TestReplayConnectionCacheSharesOneScanAndEvictsPreviousLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := ensureReplayDirectory()
	if err != nil {
		t.Fatal(err)
	}
	const line = `{"sequence":1,"connection_id":"conn","type":"text_delta"}` + "\n"
	for _, id := range []string{"session-a", "session-b"} {
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !replayChangeTimeSupported(t, filepath.Join(dir, "session-a.jsonl")) {
		t.Skip("filesystem has no file change timestamp")
	}
	var reads replayListingReads
	now := time.Now()
	c := replayConnectionCache{readAll: reads.readAll, now: func() time.Time { return now }}
	for i, id := range []string{"session-a", "session-b", "session-a"} {
		if _, _, _, err := c.list(id); err != nil {
			t.Fatal(err)
		}
		now = now.Add(replayTimestampWindow)
		var group sync.WaitGroup
		for range 4 {
			group.Go(func() {
				conns, _, ok, err := c.list(id)
				if err != nil || !ok || len(conns) != 1 {
					t.Errorf("%s connections %v, exists %v, err %v", id, conns, ok, err)
				}
			})
		}
		group.Wait()
		// One scan on discovery, then one shared scan after the window.
		if want := int64((i + 1) * 2 * len(line)); reads.bytes != want {
			t.Fatalf("after listing %s: read %d log bytes, want %d", id, reads.bytes, want)
		}
	}
}

func TestReplayConnectionCacheSameTimestampTick(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	log, err := openReplayLog("coarse")
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	const record = `{"sequence":1,"connection_id":"alpha"}`
	if err := log.append([]byte(record), false); err != nil {
		t.Fatal(err)
	}
	if !replayChangeTimeSupported(t, log.path) {
		t.Skip("filesystem has no file change timestamp")
	}

	// Keep the real inode, size, mtime and ctime identical. Vary only the
	// bytes delivered by a read, as with two equal-size writes in one tick.
	// The RPC host's clock is ahead of the filesystem clock. A freshly
	// observed version still needs the full local observation window.
	now := time.Now().Add(3 * time.Second)
	id := "alpha"
	reads := 0
	c := replayConnectionCache{now: func() time.Time { return now }}
	c.readAll = func(r io.Reader) ([]byte, error) {
		data, err := io.ReadAll(r)
		reads++
		if reads == 2 {
			// A tick ending during the read cannot certify those bytes.
			now = now.Add(2 * replayTimestampWindow)
		}
		return bytes.ReplaceAll(data, []byte("alpha"), []byte(id)), err
	}
	for _, want := range []string{"alpha", "bravo", "delta", "delta"} {
		id = want
		conns, _, _, err := c.list("coarse")
		if err != nil || len(conns) != 1 || conns[0].ConnectionID != want {
			t.Fatalf("after write of %q: connections %+v, err %v", want, conns, err)
		}
	}
	if reads != 3 {
		t.Fatalf("read the log %d times, want two unsettled scans and one cache fill", reads)
	}
}

func TestListConnectionsCacheTracksLogChanges(t *testing.T) {
	const id = "cache-log"
	const renamed = "cache-renamed"
	const rewrite = "GMH_TEST_REWRITE_REPLAY_LOG"
	if os.Getenv(rewrite) == "1" {
		path, err := replayLogPath(id)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.ReplaceAll(data, []byte("alpha"), []byte("delta"))
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		return
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// Discovery must work while another store holds the session writer lease.
	store, err := session.Open(id, session.OpenOptions{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	type reply struct {
		Type  string
		Error string
		Data  listConnectionsPage
	}
	page := func(s *Server, id, after string) reply {
		t.Helper()
		var out bytes.Buffer
		s.out = &out
		s.handleQuery(Request{Type: "list_connections", Session: id, AfterConnection: after})
		var resp reply
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	var cached Server
	now := time.Now()
	cached.connectionCache.now = func() time.Time { return now }
	check := func(id, after, wantType string) listConnectionsPage {
		t.Helper()
		got := page(&cached, id, after)
		fresh := page(&Server{}, id, after)
		if got.Type != wantType || !reflect.DeepEqual(got, fresh) {
			t.Fatalf("%s after %q: cached %+v, fresh %+v, want %s", id, after, got, fresh, wantType)
		}
		return got.Data
	}
	warm := func(id string) {
		t.Helper()
		check(id, "", "response")
		now = now.Add(replayTimestampWindow)
		check(id, "", "response")
	}

	log, err := openReplayLog(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.close() })
	const first = `{"sequence":2,"connection_id":"alpha","type":"turn_started"}`
	const second = `{"sequence":7,"connection_id":"bravo","type":"replay_boundary"}`
	for _, line := range []string{first, second} {
		if err := log.append([]byte(line), false); err != nil {
			t.Fatal(err)
		}
	}
	warm(id)
	if err := log.append([]byte(`{"sequence":9,"connection_id":"bravo","type":"replay_capped"}`), true); err != nil {
		t.Fatal(err)
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	if got := check(id, "alpha", "response"); got.ReplayLog != replayHealthCapped {
		t.Fatalf("after append: %+v", got)
	}
	// Use an exactly representable mtime so restoring it in the child tests
	// same-size, same-mtime invalidation on every supported filesystem.
	stamp := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(log.path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	// Warm this entry using real elapsed time so the external writer's
	// real filesystem timestamp has advanced even on a coarse volume.
	cached.connectionCache.now = nil
	check(id, "", "response")
	time.Sleep(replayTimestampWindow)
	check(id, "", "response")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestListConnectionsCacheTracksLogChanges$")
	cmd.Env = append(os.Environ(), rewrite+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("rewrite by another process: %v: %s", err, output)
	}
	check(id, "alpha", "error")
	check(id, "delta", "response")
	now = time.Now()
	cached.connectionCache.now = func() time.Time { return now }
	warm(id)

	// Replace the inode, preserving size and mtime.
	data, err := os.ReadFile(log.path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := log.path + ".new"
	if err := os.WriteFile(replacement, bytes.ReplaceAll(data, []byte("delta"), []byte("omega")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := publishReplayFile(replacement, log.path); err != nil {
		t.Fatal(err)
	}
	check(id, "omega", "response")
	warm(id)
	if err := os.Truncate(log.path, int64(len(first)+1)); err != nil {
		t.Fatal(err)
	}
	if got := check(id, "", "response"); got.ReplayLog != replayHealthOK || len(got.Connections) != 1 {
		t.Fatalf("after truncation: %+v", got)
	}
	warm(id)
	if err := store.Rename(renamed); err != nil {
		t.Fatal(err)
	}
	check(id, "", "error")
	warm(renamed)

	// An ordinary writer rotation drops the old connection and its cursor.
	rotating, err := openReplayLogExisting(renamed)
	if err != nil {
		t.Fatal(err)
	}
	defer rotating.close()
	oldCap := replayLogByteCap
	t.Cleanup(func() { replayLogByteCap = oldCap })
	replayLogByteCap = int64(len(second) + 1)
	if err := rotating.appendRotated([]byte(second), true, "bravo"); err != nil {
		t.Fatal(err)
	}
	check(renamed, "omega", "error")
	check(renamed, "", "response")
}

func BenchmarkListConnectionsNearCap(b *testing.B) {
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	const id = "bench-list"
	path, err := replayLogPath(id)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		b.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		b.Fatal(err)
	}
	// Short connection IDs require many records to fill a real RPC page.
	// Pad their events so the same fixture also exercises a near-64 MiB log.
	w := bufio.NewWriter(f)
	padding := strings.Repeat("x", 800)
	for i := range 75_000 {
		fmt.Fprintf(w, "{\"sequence\":1,\"connection_id\":\"conn-xxxxxxxxxxxxxxxx-%06d\",\"type\":\"turn_started\",\"text\":\"%s\"}\n", i, padding)
	}
	if err := w.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	if info.Size() < maxReplayLogBytes*95/100 || info.Size() > maxReplayLogBytes {
		b.Fatalf("fixture size %d outside near-cap range", info.Size())
	}
	var out bytes.Buffer
	s := &Server{out: &out}
	var reads replayListingReads
	s.connectionCache.readAll = reads.readAll
	req := Request{ID: "lc", Type: "list_connections", Session: id}
	s.handleQuery(req)
	var first struct {
		Data struct {
			Next string `json:"next_after_connection"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &first); err != nil || first.Data.Next == "" {
		b.Fatalf("first page has no cursor: %v", err)
	}
	// Warm the observed version with the production clock, outside timed
	// loops, including when only a Cached sub-benchmark is selected.
	time.Sleep(replayTimestampWindow)
	if _, _, _, err := s.connectionCache.list(id); err != nil {
		b.Fatal(err)
	}
	for _, page := range []struct{ name, after string }{{"FirstPage", ""}, {"NextPage", first.Data.Next}} {
		for _, mode := range []string{"Fresh", "Cached"} {
			b.Run(page.name+"/"+mode, func(b *testing.B) {
				req.AfterConnection = page.after
				start := reads.bytes
				b.ReportAllocs()
				for b.Loop() {
					if mode == "Fresh" {
						s.connectionCache.health = ""
					}
					out.Reset()
					s.handleQuery(req)
				}
				if !bytes.Contains(out.Bytes(), []byte(`"type":"response"`)) {
					b.Fatal("list_connections did not return a page")
				}
				b.ReportMetric(float64(reads.bytes-start)/float64(b.N), "log-B/op")
			})
		}
	}
}

func replayChangeTimeSupported(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	change, err := fileguard.ChangeTime(f, info)
	return err == nil && change != 0
}
