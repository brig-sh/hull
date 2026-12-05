// store-driver is the store workload's driver: a hegel state machine that
// runs pulls, image removals, sweeps and instance-record writes as separate
// worker processes on the storehost, kills some of them part-way, and checks
// what hull's store promises against a model.
//
// It reads the store directly from the shared volume, as another hull
// process on the same machine would.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/lifecycle"
	"github.com/google/go-containerregistry/pkg/crane"
	"hegel.dev/go/hegel"

	"github.com/brig-sh/hull/antithesis/internal/fixtures"
)

var (
	storeDir     = envOr("STORE_DIR", "/store")
	agentSocket  = envOr("AGENT_SOCKET", "/ctl/agent.sock")
	registryHost = envOr("REGISTRY_HOST", "registry.localhost:5000")
	registryAdm  = envOr("REGISTRY_ADMIN", "http://registry.localhost:5001")
	epochFile    = envOr("EPOCH_FILE", "/ctl/epoch")
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

var agentClient = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", agentSocket)
	},
}}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	set, err := fixtures.Build()
	if err != nil {
		log.Fatalf("build fixtures: %v", err)
	}
	w := newWorkload(set)

	// Wait for the storehost agent, then the registry: every fixture
	// resolves to the digest the driver built.
	waitFor("storehost agent", func() error { _, err := w.agentEpoch(2 * time.Second); return err })
	waitFor("registry", func() error {
		for _, p := range set.Pulls() {
			if p.Ref == fixtures.RepoMoving {
				continue
			}
			d, err := crane.Digest(registryHost+"/"+p.Ref, crane.WithPlatform(platform(p.Platform)))
			if err != nil {
				return err
			}
			if d != p.Digests[0] {
				return fmt.Errorf("%s resolves to %s, want %s", p.Ref, d, p.Digests[0])
			}
		}
		return nil
	})
	lifecycle.SetupComplete(map[string]any{"alpha": set.Alpha.Digest, "beta": set.Beta.Digest})
	log.Printf("setup complete; waiting for /tmp/workload-active")
	for {
		if _, err := os.Stat("/tmp/workload-active"); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	assert.Reachable("the workload starts", nil)
	if s := os.Getenv("EVENTUALLY_AFTER_SECONDS"); s != "" {
		n, _ := strconv.Atoi(s)
		go func() {
			time.Sleep(time.Duration(n) * time.Second)
			w.eventually()
		}()
	}

	hegel.Workload(func(tc hegel.TestCase) {
		m := &machine{w: w}
		hegel.RunStateful(tc, m,
			hegel.WithBoundedConcurrency(4),
			hegel.WithStatefulStepCount(math.MaxInt),
		)
	}, hegel.WithPhases(hegel.PhaseGenerate), hegel.SuppressHealthCheck(hegel.AllHealthChecks()...))
}

func waitFor(what string, f func() error) {
	last := ""
	for {
		err := f()
		if err == nil {
			log.Printf("%s is ready", what)
			return
		}
		if err.Error() != last {
			last = err.Error()
			log.Printf("waiting for %s: %v", what, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// opResponse mirrors the agent's OpResponse.
type opResponse struct {
	Epoch  string `json:"epoch"`
	Killed bool   `json:"killed"`
	Exit   int    `json:"exit"`
	Result struct {
		Digest   string   `json:"digest"`
		Refused  bool     `json:"refused"`
		Removed  []string `json:"removed"`
		Error    string   `json:"error"`
		NotFound bool     `json:"notFound"`
	} `json:"result"`
	Stderr string `json:"stderr"`
}

// ok reports whether the worker finished and reported no error.
func (r *opResponse) ok() bool { return !r.Killed && r.Exit == 0 && r.Result.Error == "" }

type workload struct {
	set    *fixtures.Set
	nextID atomic.Int64
	// agentRunning is how many workers the agent last said were running.
	agentRunning atomic.Int64
	seq          atomic.Int64

	mu       sync.Mutex
	epoch    string
	inflight map[int64]*op
	inst     map[string]*instHistory

	rmiActive  map[string]int
	rmiLastEnd map[string]time.Time

	// evMu is held by the eventually for good; rules take it shared.
	evMu sync.RWMutex
}

type op struct {
	id      int64
	args    []string
	started time.Time
}

func newWorkload(set *fixtures.Set) *workload {
	return &workload{set: set, inflight: map[int64]*op{}, inst: map[string]*instHistory{},
		rmiActive: map[string]int{}, rmiLastEnd: map[string]time.Time{}}
}

func (w *workload) agentEpoch(timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://agent/health", nil)
	resp, err := agentClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var h struct {
		Epoch   string
		Running int
	}
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return "", err
	}
	w.noteEpoch(h.Epoch)
	w.agentRunning.Store(int64(h.Running))
	return h.Epoch, nil
}

// noteEpoch resets the model when the storehost has restarted and wiped
// the store.
func (w *workload) noteEpoch(e string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e == "" || e == w.epoch {
		return
	}
	if w.epoch != "" {
		log.Printf("storehost epoch %s -> %s: store was wiped, model reset", w.epoch, e)
		assert.Sometimes(true, "the storehost restarts and the workload carries on", nil)
	}
	w.epoch = e
	// The wipe removed every record, so none is known to exist any more.
	// The rest of each history stays: an operation sent before the restart
	// can still reach the new agent and run against the new store, a delete
	// after a create, or a save after a read.
	for _, h := range w.inst {
		h.createdAt, h.createdSent = time.Time{}, time.Time{}
	}
}

func (w *workload) currentEpoch() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.epoch
}

// run runs one worker operation and blocks until it ends or the timeout
// passes. A timed-out request leaves the worker running.
func (w *workload) run(args []string, timeout time.Duration) (*opResponse, error) {
	id := w.nextID.Add(1)
	w.mu.Lock()
	w.inflight[id] = &op{id: id, args: args, started: time.Now()}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.inflight, id)
		w.mu.Unlock()
	}()
	body, _ := json.Marshal(map[string]any{"id": id, "args": args})
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://agent/op", bytes.NewReader(body))
	resp, err := agentClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var r opResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode %q: %w", data, err)
	}
	w.noteEpoch(r.Epoch)
	return &r, nil
}

func (w *workload) kill(id int64) {
	body, _ := json.Marshal(map[string]any{"id": id})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://agent/kill", bytes.NewReader(body))
	if resp, err := agentClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (w *workload) inflightOps() []*op {
	w.mu.Lock()
	defer w.mu.Unlock()
	ops := make([]*op, 0, len(w.inflight))
	for _, o := range w.inflight {
		ops = append(ops, o)
	}
	return ops
}

// stopFaults stops Antithesis faults for the rest of the timeline.
func stopFaults() {
	cmd := os.Getenv("ANTITHESIS_STOP_FAULTS")
	if cmd == "" {
		return
	}
	if out, err := exec.Command(cmd, "3600").CombinedOutput(); err != nil {
		log.Printf("stop faults: %v: %s", err, out)
	}
}
