// store-worker runs one store operation in its own process, the way one hull
// command does, and prints its outcome as one JSON line on stdout.
//
// Usage:
//
//	store-worker pull <ref> <platform>
//	store-worker rmi <digest>
//	store-worker sweep
//	store-worker inst-create <id> <digest> <status> <seq>
//	store-worker inst-save <id> <digest> <status> <seq>
//	store-worker inst-delete <id>
//
// The store is at $STORE_DIR. The agent may SIGKILL the process at any
// point, which is the interruption hull's store must survive.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
)

// Result is the worker's outcome.
type Result struct {
	Digest  string   `json:"digest,omitempty"`
	Refused bool     `json:"refused,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Error   string   `json:"error,omitempty"`
	// NotFound and Exists classify errors the driver's model treats as
	// ordinary outcomes rather than failures.
	NotFound bool `json:"notFound,omitempty"`
	Exists   bool `json:"exists,omitempty"`
}

func main() {
	res := run(os.Args[1:])
	_ = json.NewEncoder(os.Stdout).Encode(res)
}

func run(args []string) (res Result) {
	if len(args) == 0 {
		return Result{Error: "no operation"}
	}
	s, err := store.New(os.Getenv("STORE_DIR"))
	if err != nil {
		return Result{Error: fmt.Sprintf("open store: %v", err)}
	}
	fail := func(err error) Result {
		return Result{
			Error:    err.Error(),
			NotFound: errors.Is(err, store.ErrImageNotFound) || errors.Is(err, store.ErrInstanceNotFound),
			Exists:   errors.Is(err, store.ErrInstanceExists),
		}
	}
	need := func(n int) bool { return len(args) == n+1 }
	switch op := args[0]; {
	case op == "pull" && need(2):
		c := ociclient.New(s)
		c.Quiet = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		r, err := c.PullPlatform(ctx, args[1], args[2])
		if err != nil {
			return fail(err)
		}
		return Result{Digest: r.Digest}
	case op == "rmi" && need(1):
		// What hull rmi does without --force: refuse while any instance
		// record names the image, else remove it.
		holders, err := s.ImageHolders(args[1])
		if err != nil {
			return fail(err)
		}
		if len(holders) > 0 {
			return Result{Refused: true}
		}
		if err := s.DeleteImage(args[1]); err != nil {
			return fail(err)
		}
		return Result{}
	case op == "sweep" && need(0):
		removed, err := s.SweepStaging()
		if err != nil {
			r := fail(err)
			r.Removed = removed
			return r
		}
		return Result{Removed: removed}
	case (op == "inst-create" || op == "inst-save") && need(4):
		seq, err := strconv.Atoi(args[4])
		if err != nil {
			return fail(err)
		}
		if op == "inst-create" {
			if _, err := s.CreateInstance(args[1]); err != nil {
				return fail(err)
			}
		}
		// The sequence number rides in PID, so every save is attributable.
		st := &store.InstanceState{ID: args[1], ImageDigest: args[2], Status: args[3], PID: seq}
		if err := s.SaveInstance(st); err != nil {
			return fail(err)
		}
		return Result{}
	case op == "inst-delete" && need(1):
		if err := s.DeleteInstanceRecord(args[1]); err != nil {
			return fail(err)
		}
		if err := s.DeleteInstance(args[1]); err != nil {
			return fail(err)
		}
		return Result{}
	default:
		return Result{Error: fmt.Sprintf("bad operation %q", args)}
	}
}
