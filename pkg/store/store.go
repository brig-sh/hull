// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Store manages persistent state for hull images and instances
type Store struct {
	rootDir string
	mu      sync.RWMutex
}

// ImageMetadata holds metadata about a pulled OCI image
type ImageMetadata struct {
	Ref      string            `json:"ref"`
	Digest   string            `json:"digest"`
	PulledAt time.Time         `json:"pulledAt"`
	Labels   map[string]string `json:"labels,omitempty"`
	Size     int64             `json:"size"`
	// Platform is the os/arch[/variant] the image was pulled for. Empty on
	// records from before the field existed, which were all default pulls.
	Platform string `json:"platform,omitempty"`
	// IndexDigest is the digest of the multi-arch index the reference
	// resolved through, when it resolved through one. Digest above is the
	// per-platform manifest digest, which is what the store is keyed by --
	// but a user pinning a multi-arch image pins the index digest, and that
	// digest names bytes the store never holds. Recording it here is what
	// lets `hull run repo@sha256:<index digest>` find the platform variant
	// on disk instead of going back to the registry.
	//
	// Empty for a single-arch image, and on records from before the field
	// existed. Those keep resolving by tag and by manifest digest; only an
	// index digest pin needs a re-pull to record one.
	IndexDigest string `json:"indexDigest,omitempty"`
}

// InstanceState holds the state of a running or stopped instance
type InstanceState struct {
	ID string `json:"id"`
	// ContainerID is the ID of the instance's containerd container on
	// Linux, which ctr's commands take where hull's take the name. It is
	// empty on macOS, which has no container.
	ContainerID string    `json:"containerId,omitempty"`
	ImageDigest string    `json:"imageDigest"`
	PID         int       `json:"pid"`
	QMPSocket   string    `json:"qmpSocket"`
	Status      string    `json:"status"` // StatusCreating, StatusStarting, "running", "stopped", "error"
	StartTime   time.Time `json:"startTime"`
	LogFile     string    `json:"logFile"`
	CmdLine     []string  `json:"cmdLine"`
	BundleDir   string    `json:"bundleDir"`
	MAC         string    `json:"mac,omitempty"`
	IP          string    `json:"ip,omitempty"`
	// ExitCode is the guest process's exit status when one could be
	// observed, nil otherwise. A stopped instance with a nil code ended
	// without a reportable status: today only one-shot jobs, which run
	// their command through the guest agent, can report one.
	ExitCode *int `json:"exitCode,omitempty"`
	// ExitedAt is when the instance was observed to have ended; zero while
	// running or when the end was never observed.
	ExitedAt time.Time `json:"exitedAt,omitempty"`
	// StoppedByUser records that this instance was stopped deliberately
	// (`hull stop`), as opposed to having died. A supervisor must not
	// restart it whatever its policy says: docker's restart manager makes the
	// same distinction, and without it "stop" is undone within a poll.
	StoppedByUser bool `json:"stoppedByUser,omitempty"`
	// Backend is the VMM type (qemu | vz | hvi) this instance ran under,
	// persisted so telemetry can tag the `metrics` and `end` events a
	// later `exec` attach or `stop` emits. Empty on instances created
	// before this field existed, and on a process instance, which has no
	// VMM.
	Backend string `json:"backend,omitempty"`
	// Network is the network an instance on Linux was run with: none, the
	// --net mode that attached it, such as shared, or gateway, for one on a
	// hull network-gateway. It is empty on macOS, whose network is in
	// CmdLine, and for a container hull did not create or created before it
	// recorded one.
	Network string `json:"network,omitempty"`
	// GatewaySocket is the control socket of the network gateway an
	// instance on Linux joined, absolute, when Network is gateway. It is
	// empty on macOS, whose gateway socket is in CmdLine, and for an
	// instance an older hull created.
	GatewaySocket string `json:"gatewaySocket,omitempty"`
	// TelemetryEndSent guards the telemetry `end` event to exactly once
	// across the foreground exit path and `stop`.
	TelemetryEndSent bool `json:"telemetryEndSent,omitempty"`
	// Isolation is the substrate the instance runs on: microvm or process.
	// Empty on a record from before the field existed, which was a
	// microVM. A value this hull does not know is refused by every command
	// that would act on the instance.
	Isolation string `json:"isolation,omitempty"`
	// ProcessStart is the kernel's start time of PID when a process
	// instance launched, so a recycled pid is never taken for the
	// instance's process.
	ProcessStart string `json:"processStart,omitempty"`
	// ProcessGroup is the process group a process instance runs in, equal
	// to its PID, detached or not. A child that outlives the root is still
	// found by it.
	ProcessGroup int `json:"processGroup,omitempty"`
	// ProcessToken is a random value that names the marker file of a
	// process instance, written before the first process starts. Only the
	// instance's sandbox lets a process read that file, so a process
	// adopted by launchd that left the instance's group is still found by
	// asking the kernel what its sandbox allows.
	ProcessToken string `json:"processToken,omitempty"`
	// LoopbackPorts are the localhost TCP ports a process instance may
	// connect to.
	LoopbackPorts []int `json:"loopbackPorts,omitempty"`
	// LoopbackAddr is the address a process instance reaches its allowed
	// loopback ports at, which the workload also finds in
	// HULL_LOOPBACK_ADDR: 127.0.0.1 on macOS, and on Windows the instance's
	// own 127.x.y.z, where hull's relay listens. Empty on Linux, where the
	// container has a network of its own.
	LoopbackAddr string `json:"loopbackAddr,omitempty"`
	// Volumes are the host directories a process instance may use, as
	// real paths, written "/p" or "/p:ro".
	Volumes []string `json:"volumes,omitempty"`
	// HostBinary is the real absolute path of the host binary a process
	// instance runs in place of an image.
	HostBinary string `json:"hostBinary,omitempty"`
	// HostBinaryDigest is HostBinary's digest when the run recorded it,
	// "sha256:<hex>"; every start and exec checks the binary against it.
	HostBinaryDigest string `json:"hostBinaryDigest,omitempty"`
	// Init is the first process of a process instance: hull for hull's
	// init, urunit, or none for the command itself. Empty on a microVM and
	// on a record an older hull wrote.
	Init string `json:"init,omitempty"`
	// Idle is true when a process instance runs hull's init with no
	// command, by --idle: the image's entrypoint and cmd are not run.
	Idle bool `json:"idle,omitempty"`
	// ProxyAddr is the address of the gateway proxy member a process
	// instance on macOS or Windows uses, which the workload finds in
	// HTTP_PROXY and HTTPS_PROXY. Empty when it joined no gateway.
	ProxyAddr string `json:"proxyAddr,omitempty"`
	// Userns is on when a process instance on Linux runs in a user
	// namespace, and off when it runs without one. Empty elsewhere.
	Userns string `json:"userns,omitempty"`
	// UsernsFallback is why a process instance on Linux runs without a
	// user namespace, when Userns is off.
	UsernsFallback string `json:"usernsFallback,omitempty"`
	// AppContainer is the AppContainer profile a process instance on
	// Windows runs in.
	AppContainer string `json:"appContainer,omitempty"`
	// Grants are the access entries the run gave that profile's SID, as
	// "<access>:<path>", which rm takes back.
	Grants []string `json:"grants,omitempty"`
	// VMMGroupLeader records, on Windows, that the VMM was started as the
	// leader of a process group of its own on a console of its own. Only
	// then can a console control event be sent to it alone: a group id that
	// names no group is taken as 0, which is every process on the console,
	// and a foreground VMM shares the user's console with their shell. It is
	// false on other systems, and on records an older hull wrote, which are
	// then ended without the event.
	VMMGroupLeader bool `json:"vmmGroupLeader,omitempty"`
}

// StatusStarting marks the one moment an instance has no pid to record: the
// VMM is about to be spawned, or has just been spawned and its pid has not
// been written yet.
//
// It exists so that no VMM is ever running without a record of it. hull used to
// write the record only after exec had succeeded, and a SIGKILL of hull in
// between left a live VMM that `ps` could not see, `stop` could not reach and
// `rm` answered "instance not found" for -- while the directory kept the name
// permanently squatted, so every later run failed ErrInstanceExists. A record
// written before the spawn turns that into an instance an operator can see and
// remove.
//
// Anything asking "is this usable?" must read it as not-running: it carries no
// pid, so there is nothing to signal, attach to or sample.
const StatusStarting = "starting"

// StatusUnreadable is not written into state.json. ListInstances uses it when
// the directory is there but the record cannot be read, so ps can show the
// name instead of dropping it. The row has no pid: a file that did not parse
// must not be signalled, and ps must not write a stub back over it.
const StatusUnreadable = "unreadable"

// StatusCreating marks the window between CreateInstance and the first
// StatusStarting record: the instance directory exists, a registry pull and
// bundle preparation are under way, and no VMM exists yet to have a pid.
//
// Without a record here, that whole window -- several seconds on a cold
// pull -- read as a missing state.json, which GetInstance reports as
// ErrInstanceStateUnreadable. ps then showed a healthy run as "unreadable",
// the same word a corrupt state file earns, right next to the documented
// advice that `hull rm` clears an unreadable directory. Running it against
// a pull in progress removed its directory; run could then recreate it and
// boot anyway. Preventing that removal race needs a separate creation lease.
//
// A missing state.json now means a crash between CreateInstance's Mkdir and
// run's first SaveInstance -- a few lines of Go, not an image pull.
// StatusStarting with no pid still has to be read as possibly live, because
// the VMM may already have been spawned when the pid write is lost; here
// the spawn itself has not happened yet, so instanceMayHaveVMM, rm and
// store compact can -- and do, by not matching this status at all -- treat
// a "creating" record as idle, with no VMM to signal or protect.
const StatusCreating = "creating"

var ErrInstanceNotFound = errors.New("instance not found")

// ErrInstanceStateUnreadable means the instance directory is present but
// state.json is missing, unreadable, or not JSON. It is not
// ErrInstanceNotFound. That error is only a name with no directory, because
// callers treat the words "instance not found" as proof the VM is gone.
var ErrInstanceStateUnreadable = errors.New("instance state is unreadable")
var ErrInstanceExists = errors.New("instance already exists")
var ErrImageNotFound = errors.New("image not found")
var ErrInvalidInstanceID = errors.New("invalid instance name")

// ValidateInstanceID rejects any id that is not a single safe path element.
//
// The store lays every instance out as <root>/instances/<id>, so the id is a
// directory name, not a path: one carrying a separator or a ".." component
// places the bundle, the state file and the log outside the store, where the
// instance is invisible to ps and where DeleteInstance would later recurse.
// The compose front-end already validates container_name this way; the store
// owns the layout, so the check belongs here too and covers every caller.
func ValidateInstanceID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: the name is empty", ErrInvalidInstanceID)
	}
	if id == "." || id == ".." || id != filepath.Base(id) ||
		strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return fmt.Errorf("%w %q: a name is a single path element, with no '/', '\\' or '..'",
			ErrInvalidInstanceID, id)
	}
	// Beyond path safety: the id is printed, matched and parsed, so it has to be
	// something those operations can survive.
	//
	// The rule above admitted newlines, and `hull ps` prints the id into a
	// table that brig parses line by line -- so one instance could forge a row
	// for another, and brig's Running("victim") returned true for a VM that did
	// not exist. It also admitted ESC (escapes straight to the terminal, on a
	// path the guest-output filter does not cover), spaces and colons (which
	// urunc's qemu backend splits its argv on), and names of any length.
	//
	// This is the same shape compose already enforces for container_name, so
	// nothing that works through compose is affected.
	if len(id) > maxInstanceIDLen {
		return fmt.Errorf("%w %q: a name is at most %d characters",
			ErrInvalidInstanceID, id, maxInstanceIDLen)
	}
	if !instanceIDPattern.MatchString(id) {
		return fmt.Errorf("%w %q: a name starts with a letter or digit and contains only "+
			"letters, digits, '.', '_' and '-'", ErrInvalidInstanceID, id)
	}
	return nil
}

// maxInstanceIDLen bounds a name at the filesystem's own limit for one path
// component. Anything longer cannot become a directory anyway, so this reports
// it as a bad name rather than as a mkdir failure later.
//
// Not tightened further on purpose: an existing test pins a 200-character name
// as valid, and there is no reason beyond neatness to break that.
const maxInstanceIDLen = 255

// instanceIDPattern is what a name may contain. Deliberately narrow: everything
// outside it has bitten somebody once already.
var instanceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// New creates a new Store at the given root directory
func New(rootDir string) (*Store, error) {
	// Expand home directory if needed
	if rootDir == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to get home directory: %w", err)
		}
		rootDir = home
	} else if len(rootDir) > 0 && rootDir[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to get home directory: %w", err)
		}
		rootDir = filepath.Join(home, rootDir[1:])
	}

	if err := ensureRoot(rootDir); err != nil {
		return nil, fmt.Errorf("failed to create store root: %w", err)
	}

	store := &Store{rootDir: rootDir}

	// Create subdirectories. Each gets an owner-only list of its own on
	// Windows; see ensureStoreDir.
	for _, subdir := range []string{"images", "instances"} {
		if err := ensureStoreDir(filepath.Join(rootDir, subdir)); err != nil {
			return nil, fmt.Errorf("failed to create store subdirectory %s: %w", subdir, err)
		}
	}

	return store, nil
}

// SaveImage stores image metadata and returns the image directory path.
//
// A pull that finds its digest already complete calls this to record the
// reference it resolved, on an image other processes may be reading. The
// file is replaced by a rename, never rewritten in place, and under the store
// lock, so a reader sees the old metadata or the new and never an empty or
// half-written file: `hull prune` deletes an image whose metadata it cannot
// read.
func (s *Store) SaveImage(digest string, metadata *ImageMetadata) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockFile()
	if err != nil {
		return "", err
	}
	defer unlock()

	imageDir := s.ImageDir(digest)
	if err := os.MkdirAll(imageDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create image directory: %w", err)
	}

	if err := WriteImageMetadata(imageDir, metadata); err != nil {
		return "", err
	}

	return imageDir, nil
}

// RefreshImage rewrites the metadata of an image that is already published,
// as a pull that finds its digest complete does to record the reference it
// resolved.
//
// Unlike SaveImage it never creates the image directory. Another process can
// remove the image, or be halfway through replacing it, between the caller
// finding it complete and this call: recreating images/<digest> then left a
// directory holding only image.json, which made a concurrent commit of the
// same digest fail with "file exists" and lose the image it had displaced.
// It returns ErrImageNotFound when the image is no longer there, or its
// directory has no rootfs, which the caller treats as a cache miss.
func (s *Store) RefreshImage(digest string, metadata *ImageMetadata) error {
	if err := ValidateImageDigest(digest); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()

	imageDir := s.ImageDir(digest)
	fi, err := os.Stat(imageDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrImageNotFound, digest)
		}
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrImageNotFound, digest)
	}
	// A directory with no rootfs is not an image, whatever else it holds: an
	// older hull's SaveImage left images/<digest> with only image.json when
	// it raced an rmi. A pull that kept it for a live holder would keep it for
	// good. Only the rootfs is checked: a rootfs from an older unpack schema
	// is still the tree a running guest booted on. On Windows the root is
	// rootfs.ext4, and the same holds for it.
	present, err := statImageRoot(imageDir)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("%w: %s has no rootfs", ErrImageNotFound, digest)
	}
	return WriteImageMetadata(imageDir, metadata)
}

// WriteImageMetadata writes image.json into an arbitrary directory. The pull
// path uses this to place the metadata inside the staging directory, so the
// rename that publishes the rootfs publishes the metadata with it: there is
// never a moment where one exists without the other.
//
// The file is written beside its final name and renamed over it, so a reader
// never finds it truncated.
func WriteImageMetadata(dir string, metadata *ImageMetadata) error {
	data, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal image metadata: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "image.json.tmp-*")
	if err != nil {
		return fmt.Errorf("failed to write image metadata: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write image metadata: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write image metadata: %w", err)
	}
	// Durability before visibility, as in SaveInstance: a rename that lands
	// before the bytes do leaves an empty image.json after a crash, and
	// prune deletes an image whose metadata it cannot read.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write image metadata: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to write image metadata: %w", err)
	}
	if err := renameRetry(tmpName, filepath.Join(dir, "image.json")); err != nil {
		return fmt.Errorf("failed to write image metadata: %w", err)
	}

	return nil
}

// isStagingDir reports whether an images/ entry is pull scaffolding rather than
// a published image. The pull path stages under <digest>.tmp-<pid> and displaces
// the previous image to <digest>.old-<pid>-<unique>. Both carry image.json,
// so the name is what distinguishes them from a published image.
func isStagingDir(name string) bool {
	return strings.Contains(name, ".tmp-") || strings.Contains(name, ".old-")
}

// ImageComplete reports whether a cached image is actually usable, i.e. both
// its metadata and its root filesystem are present: the unpacked rootfs/
// directory, or on Windows the rootfs.ext4 image.
//
// Metadata alone is not enough. An interrupted pull can leave image.json
// behind with no rootfs (os.RemoveAll of a large rootfs is not instant, and
// deletes in readdir order), and callers that trusted the metadata would then
// resolve the image as cached and fail on every subsequent run, with no way
// out but deleting the whole store by hand.
func (s *Store) ImageComplete(digest string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return imageDirComplete(s.ImageDir(digest))
}

// imageDirComplete is ImageComplete for a caller that already holds the store
// mutex.
func imageDirComplete(imageDir string) bool {
	if _, err := os.Stat(filepath.Join(imageDir, "image.json")); err != nil {
		return false
	}
	if !ImageRootPresent(imageDir) {
		return false
	}
	// A rootfs unpacked by an older hull is present and readable but does not
	// carry what the guest needs, and nothing about it looks wrong from here.
	// Treat it as a miss so the next pull rewrites it.
	return ReadUnpackSchema(imageDir) == UnpackSchema
}

// UnpackSchema is the version of the on-disk layout an image rootfs is
// unpacked with. Bump it whenever unpack starts recording something the guest
// depends on: a rootfs written by an older hull is then a cache miss and gets
// rewritten, instead of being served silently with the old contents.
//
// 1 -> 2: unpack records each entry's tar mode/uid/gid in a guest-attr xattr
// and restores the setuid/setgid bits that containerd's archive.Apply masks
// off. A schema-1 rootfs carries no records at all, so a setuid binary like
// sudo reaches the guest as a plain 0755 file owned by the host user, and
// sudo cannot elevate.
//
// On Windows the stamp versions the ext4 image layout instead: bump it
// when the lower image starts carrying something the guest depends on.
const UnpackSchema = 3

const unpackSchemaFile = "unpack-schema"

// WriteUnpackSchema stamps imageDir with the schema its rootfs was written by.
// Call it on the staging directory, before the rename that publishes it, so a
// published image always carries its own version.
func WriteUnpackSchema(imageDir string) error {
	p := filepath.Join(imageDir, unpackSchemaFile)
	return os.WriteFile(p, []byte(fmt.Sprintf("%d\n", UnpackSchema)), 0600)
}

// ReadUnpackSchema returns the schema imageDir was written by, or 1 for an
// image from before the stamp existed (which is exactly what schema 1 means).
// An unreadable or malformed stamp reads as 0, which matches no schema, so a
// damaged image is re-unpacked rather than trusted.
func ReadUnpackSchema(imageDir string) int {
	data, err := os.ReadFile(filepath.Join(imageDir, unpackSchemaFile))
	if err != nil {
		if os.IsNotExist(err) {
			return 1
		}
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return n
}

// GetImage retrieves image metadata by digest
func (s *Store) GetImage(digest string) (*ImageMetadata, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	metaPath := filepath.Join(s.ImageDir(digest), "image.json")
	data, err := readFileRetry(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrImageNotFound
		}
		return nil, fmt.Errorf("failed to read image metadata: %w", err)
	}

	var metadata ImageMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return nil, fmt.Errorf("failed to unmarshal image metadata: %w", err)
	}

	return &metadata, nil
}

// ListImages returns all stored images
func (s *Store) ListImages() ([]*ImageMetadata, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	imagesDir := s.ImagesDir()
	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		return nil, fmt.Errorf("failed to list images directory: %w", err)
	}

	var images []*ImageMetadata
	for _, entry := range entries {
		if !entry.IsDir() || isStagingDir(entry.Name()) {
			continue
		}

		metaPath := filepath.Join(imagesDir, entry.Name(), "image.json")
		data, err := readFileRetry(metaPath)
		if err != nil {
			continue // Skip invalid entries
		}

		var metadata ImageMetadata
		if err := json.Unmarshal(data, &metadata); err != nil {
			continue
		}

		images = append(images, &metadata)
	}

	return images, nil
}

// ImageRootfsDir returns the rootfs directory for an image
func (s *Store) ImageRootfsDir(digest string) string {
	return filepath.Join(s.ImageDir(digest), "rootfs")
}

// CreateInstance initializes a new instance directory
func (s *Store) CreateInstance(id string) (string, error) {
	if err := ValidateInstanceID(id); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := s.lockFile()
	if err != nil {
		return "", err
	}
	defer unlock()

	instanceDir := filepath.Join(s.rootDir, "instances", id)
	if err := os.Mkdir(instanceDir, 0700); err != nil {
		if os.IsExist(err) {
			return "", fmt.Errorf("%w: %s", ErrInstanceExists, id)
		}
		return "", fmt.Errorf("failed to create instance directory: %w", err)
	}

	for _, subdir := range []string{"bundle"} {
		if err := os.MkdirAll(filepath.Join(instanceDir, subdir), 0700); err != nil {
			return "", fmt.Errorf("failed to create instance subdirectory: %w", err)
		}
	}

	return instanceDir, nil
}

// SaveInstance persists instance state
func (s *Store) SaveInstance(state *InstanceState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()

	if err := ValidateInstanceID(state.ID); err != nil {
		return err
	}

	instanceDir := filepath.Join(s.rootDir, "instances", state.ID)
	stateFile := filepath.Join(instanceDir, "state.json")

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal instance state: %w", err)
	}

	// Temp file, then rename. os.WriteFile opens O_TRUNC and writes in place,
	// so the record spent a moment empty on every save -- and a crash or a
	// concurrent reader in that moment produced a truncated file. ps, stop
	// and inspect then had nothing they could trust, and the readers of the
	// time treated that as absence, so rm deleted the directory out from under
	// a VM that was still running. Measured on the real binary: an instance
	// dropped from ps 86 times in 62,053 probes at an ordinary save rate, and
	// brig polls hull ps.
	//
	// saveProject in the compose package has done this since it was written,
	// with a comment naming the same hazard. The instance record just never got
	// the same treatment, and round 5 doubled the number of saves per run.
	//
	// The temp file is created in the instance directory so the rename is on
	// one filesystem, and it is cleaned up on every failure path.
	tmp, err := os.CreateTemp(instanceDir, "state.json.tmp-*")
	if err != nil {
		return fmt.Errorf("failed to write instance state: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write instance state: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write instance state: %w", err)
	}
	// Durability before visibility: a rename that lands before the bytes do
	// leaves a record that is present and empty, which is the state this whole
	// change exists to make impossible.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write instance state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to write instance state: %w", err)
	}
	if err := renameRetry(tmpName, stateFile); err != nil {
		return fmt.Errorf("failed to write instance state: %w", err)
	}

	return nil
}

// DeleteInstanceRecord removes an instance's state file and nothing else.
//
// This is the undo for a record published before a VMM was spawned: when the
// spawn fails there is no process to describe, and leaving a StatusStarting
// record behind would report a VMM that never existed. The directory is left
// alone -- its lifetime belongs to the caller that created it, which removes
// the whole thing on any pre-start failure.
func (s *Store) DeleteInstanceRecord(id string) error {
	if err := ValidateInstanceID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()

	err = os.Remove(filepath.Join(s.rootDir, "instances", id, "state.json"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove instance state: %w", err)
	}
	return nil
}

// GetInstance retrieves instance state by ID
func (s *Store) GetInstance(id string) (*InstanceState, error) {
	// Validated here, not just on the write paths.
	//
	// Without this, GetInstance would read a state.json from anywhere on the
	// filesystem: `hull restore '../../../../tmp/outside/evil'` found an
	// attacker-placed record and hull then executed its cmdLine[0], the only
	// check being that argv[0] contained "vz-runner" -- satisfied by naming the
	// payload payload-vz-runner. Caller-controlled today, and one wrapper or
	// project file away from not being.
	if err := ValidateInstanceID(id); err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.readInstance(id)
}

// readInstance loads one record. The caller holds s.mu.
//
// A missing file is "not found" only when the instance directory is gone
// with it. A directory that exists without a usable state.json is a record
// we failed to read, not a name that was never here: ps has to be able to
// show it, and inspect must not answer with the absence sentence.
func (s *Store) readInstance(id string) (*InstanceState, error) {
	stateFile := filepath.Join(s.rootDir, "instances", id, "state.json")
	data, err := readFileRetry(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			if _, statErr := os.Stat(filepath.Dir(stateFile)); os.IsNotExist(statErr) {
				return nil, ErrInstanceNotFound
			} else if statErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrInstanceStateUnreadable, statErr)
			}
			return nil, fmt.Errorf("%w: state file is missing", ErrInstanceStateUnreadable)
		}
		return nil, fmt.Errorf("%w: %w", ErrInstanceStateUnreadable, err)
	}

	var state InstanceState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInstanceStateUnreadable, err)
	}

	return &state, nil
}

// ListInstances returns all stored instances
func (s *Store) ListInstances() ([]*InstanceState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	instancesDir := filepath.Join(s.rootDir, "instances")
	entries, err := os.ReadDir(instancesDir)
	if err != nil {
		return nil, fmt.Errorf("failed to list instances directory: %w", err)
	}

	var instances []*InstanceState
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		state, err := s.readInstance(entry.Name())
		if err != nil {
			// The directory disappeared between the listing and the read.
			// Anything else still occupies the name, and hiding it is what
			// made a broken record look the same as a removed VM.
			if errors.Is(err, ErrInstanceNotFound) {
				continue
			}
			instances = append(instances, &InstanceState{
				ID:     entry.Name(),
				Status: StatusUnreadable,
			})
			continue
		}

		instances = append(instances, state)
	}

	return instances, nil
}

// instancePath joins a validated id onto the instance root.
//
// These accessors return a path with no error, so an id that should never have
// reached them cannot be reported -- it can only be prevented from escaping.
// filepath.Base collapses any traversal to its last element, so the worst an
// invalid id can now do is name a sibling directory inside the store instead of
// a file anywhere on the disk. Every path that can report an error validates
// properly first; this is the backstop for the ones that cannot.
func (s *Store) instancePath(id string, rest ...string) string {
	if ValidateInstanceID(id) != nil {
		id = filepath.Base(filepath.Clean(id))
		if id == "." || id == ".." || id == string(filepath.Separator) {
			id = "invalid-instance-id"
		}
	}
	return filepath.Join(append([]string{s.rootDir, "instances", id}, rest...)...)
}

// InstanceDir returns the base directory for an instance
func (s *Store) InstanceDir(id string) string {
	return s.instancePath(id)
}

// InstanceBundleDir returns the OCI bundle directory for an instance
func (s *Store) InstanceBundleDir(id string) string {
	return s.instancePath(id, "bundle")
}

// InstanceLogFile returns the log file path for an instance
func (s *Store) InstanceLogFile(id string) string {
	return s.instancePath(id, "log")
}

// InstanceQMPSocket returns the QMP socket path for an instance
func (s *Store) InstanceQMPSocket(id string) string {
	return s.instancePath(id, "qmp.sock")
}

// InstanceAgentSocket returns the urunit-agent socket path for an instance.
// The VMM bridges this unix socket to the in-guest agent transport
// (virtio-serial on QEMU, vsock on Vz).
func (s *Store) InstanceAgentSocket(id string) string {
	return filepath.Join(s.rootDir, "instances", id, "agent.sock")
}

// DeleteInstance removes an instance directory
func (s *Store) DeleteInstance(id string) error {
	// This one recurses, so it validates even though callers resolve the
	// record first: a RemoveAll must never be handed a traversing path.
	if err := ValidateInstanceID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	instanceDir := filepath.Join(s.rootDir, "instances", id)
	// A bundle can hold a clone of an image rootfs, read-only directories
	// and all.
	return RemoveTree(instanceDir)
}

// RootDir returns the root directory of the store
func (s *Store) RootDir() string {
	return s.rootDir
}
