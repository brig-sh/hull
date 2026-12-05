// store-agent is the storehost container's main process. It runs each store
// operation the driver asks for as its own store-worker process, as separate
// hull commands would run, and kills one on request.
//
// It serves HTTP on a Unix socket in the shared control volume, so control
// traffic is not subject to network faults; the store itself is exercised
// only through the workers.
//
// At boot it wipes the store, under the store lock, and picks a new epoch.
// A container restart may lose unsynced writes, and hull makes no promise
// about power loss for its image cache, so each boot starts from empty and
// the driver discards what it knew about the previous epoch.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

type agent struct {
	epoch  string
	worker string
	store  string
	mu     sync.Mutex
	procs  map[int64]*os.Process
	killed map[int64]bool
}

// OpRequest asks for one worker run.
type OpRequest struct {
	ID   int64    `json:"id"`
	Args []string `json:"args"`
}

// OpResponse is a worker run's outcome.
type OpResponse struct {
	Epoch  string          `json:"epoch"`
	Killed bool            `json:"killed"`
	Exit   int             `json:"exit"`
	Result json.RawMessage `json:"result,omitempty"`
	Stderr string          `json:"stderr,omitempty"`
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	sock := envOr("AGENT_SOCKET", "/ctl/agent.sock")
	a := &agent{
		epoch:  rand.Text()[:10],
		worker: envOr("WORKER", "/usr/local/bin/store-worker"),
		store:  envOr("STORE_DIR", "/store"),
		procs:  map[int64]*os.Process{},
		killed: map[int64]bool{},
	}
	if err := a.wipe(); err != nil {
		log.Fatalf("wipe store: %v", err)
	}
	log.Printf("store wiped, epoch %s", a.epoch)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		running := len(a.procs)
		a.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"epoch": a.epoch, "running": running})
	})
	mux.HandleFunc("POST /op", a.handleOp)
	mux.HandleFunc("POST /kill", a.handleKill)

	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		log.Fatalf("listen %s: %v", sock, err)
	}
	log.Fatal(http.Serve(l, mux))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// wipe empties the store while holding its lock, so a driver check that
// holds the lock never sees the store vanish under it. It logs what the
// previous boot left, to report how often a restart finds damage.
func (a *agent) wipe() error {
	if err := os.MkdirAll(a.store, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(a.store, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	// Publish the new epoch before wiping, under the lock, so a reader that
	// sees the same epoch before and after a read knows no wipe overlapped it.
	epochFile := envOr("EPOCH_FILE", "/ctl/epoch")
	if err := os.WriteFile(epochFile+".tmp", []byte(a.epoch), 0o644); err != nil {
		return err
	}
	if err := os.Rename(epochFile+".tmp", epochFile); err != nil {
		return err
	}
	entries, err := os.ReadDir(a.store)
	if err != nil {
		return err
	}
	var left []string
	for _, e := range entries {
		if e.Name() == ".lock" {
			continue
		}
		if e.Name() == "images" {
			if imgs, err := os.ReadDir(filepath.Join(a.store, "images")); err == nil {
				for _, i := range imgs {
					left = append(left, "images/"+i.Name())
				}
			}
		}
		if err := os.RemoveAll(filepath.Join(a.store, e.Name())); err != nil {
			return err
		}
	}
	if len(left) > 0 {
		log.Printf("previous boot left %d image entries: %s", len(left), strings.Join(left, " "))
	}
	return nil
}

func (a *agent) handleOp(w http.ResponseWriter, r *http.Request) {
	var req OpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Args) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	resp := a.run(r.Context(), req)
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *agent) run(ctx context.Context, req OpRequest) OpResponse {
	cmd := exec.Command(a.worker, req.Args...)
	cmd.Env = append(os.Environ(), "STORE_DIR="+a.store)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	resp := OpResponse{Epoch: a.epoch}
	if err := cmd.Start(); err != nil {
		resp.Exit = -1
		resp.Stderr = err.Error()
		return resp
	}
	a.mu.Lock()
	a.procs[req.ID] = cmd.Process
	a.mu.Unlock()
	// A driver that gives up on the request does not stop the operation:
	// a hull command keeps running when nobody waits for it.
	err := cmd.Wait()
	a.mu.Lock()
	delete(a.procs, req.ID)
	resp.Killed = a.killed[req.ID]
	delete(a.killed, req.ID)
	a.mu.Unlock()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		resp.Exit = exitErr.ExitCode()
	default:
		resp.Exit = -1
	}
	if line := bytes.TrimSpace(stdout.Bytes()); len(line) > 0 && json.Valid(line) {
		resp.Result = line
	}
	resp.Stderr = tail(stderr.String(), 2000)
	if resp.Exit != 0 && !resp.Killed {
		log.Printf("op %d %v exited %d: %s", req.ID, req.Args, resp.Exit, resp.Stderr)
	}
	return resp
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func (a *agent) handleKill(w http.ResponseWriter, r *http.Request) {
	var req OpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	var ids []int64
	if req.ID < 0 {
		for id := range a.procs {
			ids = append(ids, id)
		}
	} else if _, ok := a.procs[req.ID]; ok {
		ids = append(ids, req.ID)
	}
	for _, id := range ids {
		a.killed[id] = true
		_ = syscall.Kill(-a.procs[id].Pid, syscall.SIGKILL)
	}
	a.mu.Unlock()
	fmt.Fprintf(w, "%d\n", len(ids))
}
