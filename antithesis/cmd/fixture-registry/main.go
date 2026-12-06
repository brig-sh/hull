// fixture-registry serves the store workload's fixture images from memory.
//
// It listens for the OCI distribution API on :5000 and for admin calls on
// :5001. At boot it pushes every fixture, so a restarted registry serves the
// same digests again, with the moving tag back on alpha.
package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/brig-sh/hull/antithesis/internal/fixtures"
)

const local = "127.0.0.1:5000"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	set, err := fixtures.Build()
	if err != nil {
		log.Fatalf("build fixtures: %v", err)
	}
	go func() {
		// Per-request logging would flood the run's logs.
		h := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
		log.Fatal(http.ListenAndServe(":5000", h))
	}()
	for {
		if err := push(set); err == nil {
			break
		} else {
			log.Printf("push fixtures: %v", err)
			time.Sleep(200 * time.Millisecond)
		}
	}
	log.Printf("fixtures pushed: alpha=%s beta=%s gamma=%s", set.Alpha.Digest, set.Beta.Digest, set.GammaIndexDigest)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	// POST /move?to=alpha|beta points the moving tag at one of the two.
	mux.HandleFunc("POST /move", func(w http.ResponseWriter, r *http.Request) {
		var img = set.Alpha
		switch r.URL.Query().Get("to") {
		case "alpha":
		case "beta":
			img = set.Beta
		default:
			http.Error(w, "to must be alpha or beta", http.StatusBadRequest)
			return
		}
		if err := write(fixtures.RepoMoving, img); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, img.Digest)
	})
	log.Fatal(http.ListenAndServe(":5001", mux))
}

func ref(r string) (name.Reference, error) {
	return name.ParseReference(local+"/"+r, name.Insecure)
}

func write(r string, img *fixtures.Image) error {
	ref, err := ref(r)
	if err != nil {
		return err
	}
	return remote.Write(ref, img.Image)
}

func push(set *fixtures.Set) error {
	for r, img := range map[string]*fixtures.Image{
		fixtures.RepoAlpha:  set.Alpha,
		fixtures.RepoMirror: set.Alpha,
		fixtures.RepoBeta:   set.Beta,
		fixtures.RepoMoving: set.Alpha,
	} {
		if err := write(r, img); err != nil {
			return fmt.Errorf("%s: %w", r, err)
		}
	}
	g, err := ref(fixtures.RepoGamma)
	if err != nil {
		return err
	}
	return remote.WriteIndex(g, set.Gamma)
}
