package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"

	"github.com/brig-sh/hull/antithesis/internal/fixtures"
	"github.com/brig-sh/hull/pkg/store"
)

// instWrite is one save of an instance record, identified by its sequence
// number. A zero acked time means the outcome is unknown.
type instWrite struct {
	seq   int64
	sent  time.Time
	acked time.Time
}

// instHistory is what the driver knows about one instance id in this epoch.
type instHistory struct {
	createdAt      time.Time // ack of the latest create, which includes the first save
	createdSent    time.Time // when that create was sent
	lastDeleteSent time.Time
	lastDeleteDone time.Time
	deletesPending int
	writes         []*instWrite
}

func (w *workload) history(id string) *instHistory {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.inst[id]
	if h == nil {
		h = &instHistory{}
		w.inst[id] = h
	}
	return h
}

// mayReturn says whether a read that ran from start to end may return seq:
// its write was sent before the read ended, and no write sent after it was
// acknowledged was itself acknowledged before the read started.
func (h *instHistory) mayReturn(seq int64, start, end time.Time) bool {
	var v *instWrite
	for _, wr := range h.writes {
		if wr.seq == seq {
			v = wr
		}
	}
	if v == nil || !v.sent.Before(end) {
		return false
	}
	if v.acked.IsZero() {
		return true
	}
	for _, w2 := range h.writes {
		if !w2.acked.IsZero() && w2.sent.After(v.acked) && w2.acked.Before(start) {
			return false
		}
	}
	return true
}

// checkInstance reads an instance record the way hull ps and hull rm do,
// without the store lock, and judges it against the writes the driver made.
func (w *workload) checkInstance(id string) {
	s, err := store.New(storeDir)
	if err != nil {
		return
	}
	epoch := fileEpoch()
	if epoch != w.currentEpoch() {
		w.noteEpoch(epoch) // the storehost restarted: forget the old store
		return
	}
	w.mu.Lock()
	h := w.inst[id]
	// Only a create that started after every delete had ended, with no
	// delete sent since, is known to have left a record behind.
	valid := h != nil && !h.createdAt.IsZero() && h.deletesPending == 0 &&
		h.createdSent.After(h.lastDeleteDone) && h.createdSent.After(h.lastDeleteSent)
	var lastDelete time.Time
	if h != nil {
		lastDelete = h.lastDeleteSent
	}
	w.mu.Unlock()
	if !valid {
		return
	}
	start := time.Now()
	st, getErr := s.GetInstance(id)
	list, listErr := s.ListInstances()
	end := time.Now()
	if fileEpoch() != epoch {
		return // a wipe overlapped the read
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.epoch != epoch || w.inst[id] != h || h.lastDeleteSent != lastDelete || h.deletesPending != 0 || h.createdAt.IsZero() {
		return
	}
	details := map[string]any{"id": id, "epoch": epoch}
	if getErr != nil {
		details["error"] = getErr.Error()
	} else {
		details["seq"] = st.PID
		details["status"] = st.Status
	}
	assert.Always(getErr == nil, "an instance record whose first save finished is readable", details)
	if getErr == nil {
		var seqs []int64
		for _, wr := range h.writes {
			seqs = append(seqs, wr.seq)
		}
		details["writes"] = seqs
		assert.Always(h.mayReturn(int64(st.PID), start, end),
			"an instance record reads back the latest acknowledged save or one that overlapped the read", details)
	}
	listed := false
	if listErr == nil {
		for _, li := range list {
			if li.ID == id && li.Status != store.StatusUnreadable {
				listed = true
			}
		}
	}
	assert.Always(listErr == nil && listed, "an instance record whose first save finished is listed", details)
}

// fileEpoch reads the epoch the storehost agent publishes before it wipes.
func fileEpoch() string {
	b, err := os.ReadFile(epochFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// lockStore takes the store lock, without waiting unless wait is set. It
// returns nil when the store does not exist yet or the lock is busy.
func lockStore(wait bool) (*os.File, error) {
	f, err := os.Open(filepath.Join(storeDir, ".lock"))
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func unlockStore(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
}

// checkImages checks every published image while holding the store lock,
// so no commit, removal or wipe moves a directory under the check. Only
// writes hull makes without the lock can change what it reads.
func (w *workload) checkImages(wait bool) (checked int) {
	f, err := lockStore(wait)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			assert.Sometimes(true, "the image check finds the store lock busy and skips", nil)
		}
		return 0
	}
	defer unlockStore(f)
	epoch := w.currentEpoch()
	s, err := store.New(storeDir)
	if err != nil {
		log.Printf("open store: %v", err)
		return 0
	}
	entries, err := os.ReadDir(filepath.Join(storeDir, "images"))
	if err != nil {
		return 0
	}
	staging := 0
	for _, e := range entries {
		name := e.Name()
		if strings.Contains(name, ".tmp-") || strings.Contains(name, ".old-") {
			staging++
			continue
		}
		img := w.set.ByDigest(name)
		assert.Always(img != nil, "every published image directory names a fixture digest", map[string]any{"name": name})
		if img == nil || !s.ImageComplete(name) {
			if img != nil {
				logChange("incomplete", "published image %s is not complete", name)
			}
			continue
		}
		checked++
		w.checkImage(img, epoch)
	}
	assert.Sometimes(staging > 0, "the image check sees a pull in flight or its leftovers", nil)
	assert.Sometimes(checked >= 2, "the image check finds two or more complete images", map[string]any{"checked": checked})
	return checked
}

func (w *workload) checkImage(img *fixtures.Image, epoch string) {
	dir := filepath.Join(storeDir, "images", img.Digest)
	details := map[string]any{"digest": img.Digest, "fixture": img.Name, "epoch": epoch}

	raw, readErr := os.ReadFile(filepath.Join(dir, "image.json"))
	var meta store.ImageMetadata
	parseErr := readErr
	if parseErr == nil {
		parseErr = json.Unmarshal(raw, &meta)
	}
	if parseErr != nil {
		details["error"] = parseErr.Error()
		details["image.json"] = truncate(string(raw), 600)
		details["image.json size"] = len(raw)
	}
	assert.Always(parseErr == nil, "a complete image's metadata is always readable", details)
	if parseErr == nil {
		details["meta"] = meta
		assert.Always(meta.Digest == img.Digest, "a complete image's metadata names its own digest", details)
	}

	recorded, err := readCount(filepath.Join(dir, "rootfs-entries"))
	got, walkErr := walk(filepath.Join(dir, "rootfs"))
	if walkErr != nil {
		details["walk error"] = walkErr.Error()
	}
	if err == nil && walkErr == nil {
		details["recorded entries"] = recorded
		details["found entries"] = len(got)
		assert.Always(len(got) >= recorded, "a published image is never short of the entries its pull recorded", details)
	}
	diff := diffTrees(img.Tree, got)
	if len(diff) > 0 {
		details["diff"] = diff
	}
	assert.Always(walkErr == nil && len(diff) == 0, "a complete published image holds exactly its fixture's tree", details)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func readCount(p string) (int, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

// walk reads an unpacked rootfs into a tree.
func walk(root string) (fixtures.Tree, error) {
	t := fixtures.Tree{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch m := info.Mode(); {
		case m.IsDir():
			t[rel] = fixtures.Entry{Kind: fixtures.Dir}
		case m&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			t[rel] = fixtures.Entry{Kind: fixtures.Symlink, Target: target}
		case m.IsRegular():
			sum, err := hashFile(p)
			if err != nil {
				return err
			}
			t[rel] = fixtures.Entry{Kind: fixtures.File, Size: info.Size(), SHA256: sum}
		default:
			t[rel] = fixtures.Entry{Kind: '?'}
		}
		return nil
	})
	return t, err
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// diffTrees lists up to 10 differences between the expected and found trees.
func diffTrees(want, got fixtures.Tree) []string {
	var out []string
	for p, e := range want {
		g, ok := got[p]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("missing %s (%s)", p, e))
		case g != e:
			out = append(out, fmt.Sprintf("differs %s: want %s, found %s", p, e, g))
		}
	}
	for p, g := range got {
		if _, ok := want[p]; !ok {
			out = append(out, fmt.Sprintf("extra %s (%s)", p, g))
		}
	}
	sort.Strings(out)
	if len(out) > 10 {
		out = append(out[:10], fmt.Sprintf("... and %d more", len(out)-10))
	}
	return out
}

// eventually stops faults, lets the store settle, checks what must hold
// once faults stop, and ends the timeline by exiting the driver.
func (w *workload) eventually() {
	w.evMu.Lock() // held until exit: no rule acts again
	log.Printf("eventually: stopping faults")
	stopFaults()

	deadline := time.Now().Add(5 * time.Minute)
	var epoch string
	var err error
	for time.Now().Before(deadline) {
		if epoch, err = w.agentEpoch(2 * time.Second); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	assert.Always(err == nil, "the storehost serves again once faults stop", map[string]any{"error": fmt.Sprint(err)})
	if err != nil {
		os.Exit(0)
	}
	for len(w.inflightOps()) > 0 && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	// A worker can outlive the driver's request for it: the request times
	// out, and the worker carries on, holding its staging directory. Kill
	// every worker the agent still runs, and wait until none are left, so
	// the sweep below judges a quiet store.
	w.kill(-1)
	for time.Now().Before(deadline) {
		if _, err := w.agentEpoch(2 * time.Second); err == nil && w.agentRunning.Load() == 0 {
			break
		}
		w.kill(-1)
		time.Sleep(200 * time.Millisecond)
	}

	// Instance records keep incomplete images incomplete through a pull, so
	// remove them before asking every fixture to pull.
	for _, id := range instIDs {
		_, _ = w.run([]string{"inst-delete", id}, time.Minute)
	}
	log.Printf("eventually: assertions start (epoch %s)", epoch)
	for _, p := range w.set.Pulls() {
		var r *opResponse
		for attempt := 0; attempt < 30; attempt++ {
			r, err = w.run([]string{"pull", registryHost + "/" + p.Ref, p.Platform}, 5*time.Minute)
			if err == nil && r.ok() {
				break
			}
			time.Sleep(time.Second)
		}
		details := map[string]any{"ref": p.Ref, "platform": p.Platform, "error": fmt.Sprint(err)}
		if r != nil {
			details["result"] = r.Result
			details["stderr"] = r.Stderr
		}
		assert.Always(err == nil && r.ok(), "every fixture pulls once faults stop", details)
	}
	r, err := w.run([]string{"sweep"}, 5*time.Minute)
	assert.Always(err == nil && r.ok(), "a sweep succeeds once faults stop", map[string]any{"error": fmt.Sprint(err)})

	f, err := lockStore(false)
	assert.Always(err == nil, "the store lock is free once every operation has ended", map[string]any{"error": fmt.Sprint(err)})
	if err == nil {
		entries, _ := os.ReadDir(filepath.Join(storeDir, "images"))
		var leftovers []string
		complete := map[string]bool{}
		s, _ := store.New(storeDir)
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") || strings.Contains(e.Name(), ".old-") {
				leftovers = append(leftovers, e.Name())
			} else if s != nil && s.ImageComplete(e.Name()) {
				complete[e.Name()] = true
			}
		}
		assert.Always(len(leftovers) == 0, "no pull leftovers remain after a sweep once faults stop", map[string]any{"leftovers": leftovers})
		for _, img := range w.set.Images() {
			assert.Always(complete[img.Digest], "every fixture is complete in the store after its pull once faults stop",
				map[string]any{"digest": img.Digest, "fixture": img.Name})
		}
		unlockStore(f)
	}
	n := w.checkImages(true)
	log.Printf("eventually: checked %d images; ending the timeline", n)
	os.Exit(0)
}
