package cri

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"quartermaster/pkg/hardware"
	"quartermaster/pkg/network"
	"quartermaster/pkg/secrets"
	"quartermaster/pkg/types"

	cgroupsv1 "github.com/containerd/cgroups/stats/v1"
	cgroupsv2 "github.com/containerd/cgroups/v2/stats"
	"github.com/containerd/containerd"
	containerdtypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/containers"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/containerd/oci"
	"github.com/containerd/containerd/remotes"
	"github.com/containerd/containerd/remotes/docker"
	"github.com/containerd/errdefs"
	gogoproto "github.com/gogo/protobuf/proto"
	"github.com/opencontainers/runtime-spec/specs-go"
)

// ringBuffer is a thread-safe bounded byte buffer for capturing container logs.
type ringBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	cap int // max bytes to retain
}

func newRingBuffer(cap int) *ringBuffer {
	return &ringBuffer{cap: cap}
}

func (rb *ringBuffer) Write(p []byte) (int, error) {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	if rb.buf.Len()+len(p) > rb.cap {
		excess := rb.buf.Len() + len(p) - rb.cap
		if excess < rb.buf.Len() {
			rb.buf.Next(excess)
		} else {
			rb.buf.Reset()
		}
	}
	return rb.buf.Write(p)
}

func (rb *ringBuffer) String() string {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.buf.String()
}

func (rb *ringBuffer) TailBytes(n int) string {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	b := rb.buf.Bytes()
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

// logStore holds ring buffers keyed by container ID.
type logStore struct {
	mu   sync.Mutex
	bufs map[string]*ringBuffer
}

func newLogStore() *logStore {
	return &logStore{bufs: make(map[string]*ringBuffer)}
}

func (ls *logStore) get(containerID string) *ringBuffer {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	rb, ok := ls.bufs[containerID]
	if !ok {
		rb = newRingBuffer(256 * 1024) // 256 KB per container
		ls.bufs[containerID] = rb
	}
	return rb
}

func (ls *logStore) remove(containerID string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	delete(ls.bufs, containerID)
}

// rotatingLog is a size-bounded writer for one container's persistent log.
// When the active file would exceed maxBytes it is rotated to <path>.1 and
// older backups are shifted, keeping at most maxFiles backups.  Safe for
// concurrent use; the container runtime writes stdout and stderr through it.
//
// A log-file failure (full disk, read-only mount, failed rename) is never
// fatal: Write swallows it and returns success so io.MultiWriter does not
// abort the runtime's stdout copy goroutine and take the in-memory log buffer
// down with it.  maxFiles <= 0 keeps no backups (the active file is
// truncated); maxBytes <= 0 disables rotation.
type rotatingLog struct {
	path     string
	maxBytes int64
	maxFiles int

	mu      sync.Mutex
	file    *os.File
	written int64
}

func newRotatingLog(path string, maxBytes int64, maxFiles int) (*rotatingLog, error) {
	rl := &rotatingLog{path: path, maxBytes: maxBytes, maxFiles: maxFiles}
	if err := rl.openLocked(); err != nil {
		return nil, err
	}
	return rl, nil
}

// openLocked opens (creating if needed) the active log file.  The caller must
// hold rl.mu (or own the writer exclusively, as newRotatingLog does).
func (rl *rotatingLog) openLocked() error {
	if err := os.MkdirAll(filepath.Dir(rl.path), 0750); err != nil {
		return err
	}
	f, err := os.OpenFile(rl.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	// Tighten files created by older versions with 0644.
	_ = f.Chmod(0600)
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	rl.file = f
	rl.written = fi.Size()
	return nil
}

func (rl *rotatingLog) Write(p []byte) (int, error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if rl.maxBytes > 0 && rl.written+int64(len(p)) > rl.maxBytes {
		if err := rl.rotateLocked(); err != nil {
			log.Printf("Warning: log rotation for %s failed: %v", rl.path, err)
		}
	}
	// rotateLocked may have left us without a file (a failed rotation).
	if rl.file == nil {
		if err := rl.openLocked(); err != nil {
			log.Printf("Warning: cannot reopen log %s: %v", rl.path, err)
			return len(p), nil
		}
	}

	n, err := rl.file.Write(p)
	rl.written += int64(n)
	if err != nil {
		log.Printf("Warning: write to log %s failed: %v", rl.path, err)
		return len(p), nil
	}
	return n, nil
}

// rotateLocked rotates the active file.  It always leaves rl.file either a
// valid open handle or nil (never a closed one), so Write can recover.  The
// caller must hold rl.mu.
func (rl *rotatingLog) rotateLocked() error {
	if rl.file != nil {
		rl.file.Close()
		rl.file = nil
	}

	if rl.maxFiles <= 0 {
		// No backups requested: start over in place.
		if err := rl.openLocked(); err != nil {
			return err
		}
		if err := rl.file.Truncate(0); err != nil {
			return err
		}
		rl.written = 0
		return nil
	}

	// Drop the oldest backup by shifting down: .(n-1) -> .n.
	for i := rl.maxFiles - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", rl.path, i), fmt.Sprintf("%s.%d", rl.path, i+1))
	}
	if err := os.Rename(rl.path, rl.path+".1"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return rl.openLocked()
}

func (rl *rotatingLog) Close() error {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.file == nil {
		return nil
	}
	err := rl.file.Close()
	rl.file = nil
	return err
}

// ContainerdClient is the real implementation of ContainerClient using containerd.
// configManagerLookup is a minimal interface for ConfigMap key resolution.
// The full config.ConfigManager is passed via WithConfigManager and satisfies this.
type configManagerLookup interface {
	ResolveConfigMap(name, key string) (string, error)
	ListConfigMapKeys(name string) (map[string]string, error)
}

type ContainerdClient struct {
	client    *containerd.Client
	namespace string
	secrets   *secrets.Manager    // optional: for secret injection
	netMgr    network.NetManager  // network: bridge, IPAM, port forwarding, VPN routing
	hwDetect  *hardware.Detector  // optional: for GPU device injection
	configMgr configManagerLookup // optional: for ConfigMap resolution

	logs   *logStore
	logDir string // directory for per-container log files

	// mountCleanups tracks tmp directories created for secret mounts.
	// Keyed by container ID, called on DeleteContainer.
	mountCleanups map[string]func()

	// mountMu guards mountCleanups.  CreateContainer runs on the reconcile
	// goroutine while DeleteContainer is also reachable from status-API
	// goroutines, so access must be synchronized.
	mountMu sync.Mutex

	// logMu guards logFiles, the per-container persistent log writers that
	// must be closed when the container is deleted.
	logMu    sync.Mutex
	logFiles map[string]io.Closer
}

// Per-container persistent log rotation.  A single long-running container can
// emit unbounded output, so the active file is capped and rotated.
const (
	defaultLogMaxBytes = 10 << 20 // 10 MiB active file
	defaultLogMaxFiles = 3        // keep up to 3 rotated backups
)

// setMountCleanup registers a cleanup function for a container's mounts.
func (c *ContainerdClient) setMountCleanup(containerID string, fn func()) {
	c.mountMu.Lock()
	defer c.mountMu.Unlock()
	c.mountCleanups[containerID] = fn
}

// takeMountCleanup removes and returns the cleanup registered for a container.
func (c *ContainerdClient) takeMountCleanup(containerID string) (func(), bool) {
	c.mountMu.Lock()
	defer c.mountMu.Unlock()
	fn, ok := c.mountCleanups[containerID]
	if ok {
		delete(c.mountCleanups, containerID)
	}
	return fn, ok
}

// safeMountName reports whether name is safe to use as a single path element
// when materialising secrets/ConfigMap keys into a mount directory.
func safeMountName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// setLogFile records the open persistent log writer for a container, closing
// any previous handle for the same ID so ownership stays unambiguous.
func (c *ContainerdClient) setLogFile(containerID string, f io.Closer) {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	if prev, ok := c.logFiles[containerID]; ok {
		prev.Close()
	}
	c.logFiles[containerID] = f
}

// closeLogFile closes and forgets the persistent log writer for a container.
func (c *ContainerdClient) closeLogFile(containerID string) {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	if f, ok := c.logFiles[containerID]; ok {
		f.Close()
		delete(c.logFiles, containerID)
	}
}

// NewContainerdClient initializes a new connection to the containerd socket.
func NewContainerdClient(socketPath, namespace string) (*ContainerdClient, error) {
	client, err := containerd.New(socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to containerd: %w", err)
	}

	return &ContainerdClient{
		client:        client,
		namespace:     namespace,
		logs:          newLogStore(),
		mountCleanups: make(map[string]func()),
		logFiles:      make(map[string]io.Closer),
	}, nil
}

// WithSecrets sets the secrets manager for secret injection into containers.
func (c *ContainerdClient) WithSecrets(sm *secrets.Manager) *ContainerdClient {
	c.secrets = sm
	return c
}

// WithNetManager sets the network manager for bridge, IPAM, port forwarding,
// and VPN policy routing.
func (c *ContainerdClient) WithNetManager(nm network.NetManager) *ContainerdClient {
	c.netMgr = nm
	return c
}

// WithHardwareDetector sets the hardware detector for GPU device injection.
func (c *ContainerdClient) WithHardwareDetector(hd *hardware.Detector) *ContainerdClient {
	c.hwDetect = hd
	return c
}

// WithLogDir sets the directory for persistent container log files.
// Logs are written to <logDir>/<containerID>.log in addition to the
// in-memory ring buffer, so logs survive daemon restarts.
func (c *ContainerdClient) WithLogDir(dir string) *ContainerdClient {
	c.logDir = dir
	return c
}

// WithConfigManager sets a ConfigMap resolver for env-var and volume injection.
func (c *ContainerdClient) WithConfigManager(cm configManagerLookup) *ContainerdClient {
	c.configMgr = cm
	return c
}

// withNamespace is a helper to wrap the context with the quartermaster namespace.
func (c *ContainerdClient) withNamespace(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, c.namespace)
}

// PullImage pulls an image from the registry.  If the image is already
// present locally AND the registry still points at the same digest, the
// pull is skipped and the local image is returned.  If the remote digest
// has moved (mutable tags like :latest), the image is pulled so services
// don't run stale copies forever.  Images that only exist locally (built
// on this host, never pushed) fail the registry check and are kept as-is.
// auth provides optional credentials for private registries.
func (c *ContainerdClient) PullImage(ctx context.Context, ref string, auth *types.RegistryAuth) (string, error) {
	ctx = c.withNamespace(ctx)

	fullRef := qualifyImageRef(ref)

	// Image pulls must not be bound by the caller's deadline — the reconcile
	// pass runs on a ~1 minute budget, and large images can take several
	// minutes to download.  Give the registry round-trips their own budget.
	pullCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	defer cancel()

	// Check if already present locally — only skip the registry round-trip
	// when the remote digest matches the local copy.
	if localImage, localErr := c.client.GetImage(ctx, fullRef); localErr == nil {
		info, resolveErr := c.resolveRemoteDigest(pullCtx, fullRef, auth)
		if resolveErr != nil {
			// Registry unreachable or image only exists locally — fall back
			// to the local copy rather than failing the service.
			log.Printf("PullImage %s: registry check failed (%v) — using local image", fullRef, resolveErr)
			return localImage.Name(), nil
		}
		if info.matches(localImage.Target().Digest.String()) {
			return localImage.Name(), nil
		}
		log.Printf("Image %s has an update: local=%s remote=%s — pulling", fullRef,
			localImage.Target().Digest.String()[:19], info.Remote())
	}

	log.Printf("Pulling image: %s", fullRef)

	pullOpts := []containerd.RemoteOpt{containerd.WithPullUnpack}
	if auth != nil {
		resolver, rErr := c.authenticatedResolver(pullCtx, auth)
		if rErr != nil {
			return "", fmt.Errorf("registry auth for %s: %w", fullRef, rErr)
		}
		pullOpts = append(pullOpts, containerd.WithResolver(resolver))
	}

	image, err := c.client.Pull(pullCtx, fullRef, pullOpts...)
	if err != nil {
		return "", fmt.Errorf("failed to pull image %s: %w", fullRef, err)
	}

	return image.Name(), nil
}

// CheckImageUpdate compares the local image digest with the remote registry
// manifest digest.  Returns (true, newDigest, nil) when a newer version is
// available, (false, "", nil) when up-to-date, or (false, "", error) on failure.
// auth provides optional credentials for private registries.
func (c *ContainerdClient) CheckImageUpdate(ctx context.Context, ref string, auth *types.RegistryAuth) (bool, string, error) {
	ctx = c.withNamespace(ctx)
	fullRef := qualifyImageRef(ref)

	// ── Resolve local digest ─────────────────────────────────────────
	var localDigest string
	if img, err := c.client.GetImage(ctx, fullRef); err == nil {
		localDigest = img.Target().Digest.String()
	}
	// If the image isn't present locally, there's definitely an "update".

	remote, err := c.resolveRemoteDigest(ctx, fullRef, auth)
	if err != nil {
		return false, "", err
	}

	if localDigest == "" {
		return true, remote.Remote(), nil
	}

	if !remote.matches(localDigest) {
		log.Printf("Image %s has an update: local=%s remote=%s", fullRef,
			localDigest[:19], remote.Remote()[:19])
		return true, remote.Remote(), nil
	}

	return false, "", nil
}

// remoteDigestInfo holds the registry digests for an image ref: Top is the
// digest of the resolved top-level descriptor (the index for multi-arch
// images) and Child is the digest of the platform-specific manifest selected
// for this host (empty for single-platform images).  Containerd's local image
// target can be either shape depending on what the registry served at pull
// time, so both must be accepted as "current".
type remoteDigestInfo struct {
	Top   string
	Child string
}

// Remote returns the digest most useful for reporting: the platform-specific
// child when present, otherwise the top-level digest.
func (d remoteDigestInfo) Remote() string {
	if d.Child != "" {
		return d.Child
	}
	return d.Top
}

// matches reports whether a locally-stored image digest is current.
func (d remoteDigestInfo) matches(local string) bool {
	if local == d.Top {
		return true
	}
	return d.Child != "" && local == d.Child
}

// resolveRemoteDigest queries the registry for the current digests of the
// image at fullRef.  For multi-arch indexes it also returns the digest of the
// platform-specific child manifest matching this host (GOOS/GOARCH), falling
// back to the first entry if there is no match.  auth provides optional
// credentials for private registries.
func (c *ContainerdClient) resolveRemoteDigest(ctx context.Context, fullRef string, auth *types.RegistryAuth) (remoteDigestInfo, error) {
	// ── Build resolver (authenticated if registry_auth is set) ───────
	var resolver remotes.Resolver
	if auth != nil {
		authResolver, rErr := c.authenticatedResolver(ctx, auth)
		if rErr != nil {
			return remoteDigestInfo{}, fmt.Errorf("registry auth for %s: %w", fullRef, rErr)
		}
		resolver = authResolver
	} else {
		resolver = docker.NewResolver(docker.ResolverOptions{
			Client: http.DefaultClient,
		})
	}

	// Resolve returns the name and descriptor (with digest) from the registry.
	_, desc, err := resolver.Resolve(ctx, fullRef)
	if err != nil {
		return remoteDigestInfo{}, fmt.Errorf("failed to resolve remote image %s: %w", fullRef, err)
	}

	info := remoteDigestInfo{Top: desc.Digest.String()}

	// Single-platform manifest — there is no child manifest to select.
	if !isIndexMediaType(desc.MediaType) {
		return info, nil
	}

	// Multi-arch index — fetch it and select the child manifest for this host.
	fetcher, err := resolver.Fetcher(ctx, fullRef)
	if err != nil {
		return remoteDigestInfo{}, fmt.Errorf("fetch index for %s: %w", fullRef, err)
	}
	content, err := fetcher.Fetch(ctx, desc)
	if err != nil {
		return remoteDigestInfo{}, fmt.Errorf("fetch index content for %s: %w", fullRef, err)
	}
	defer content.Close()

	raw, err := io.ReadAll(content)
	if err != nil {
		return remoteDigestInfo{}, fmt.Errorf("read index for %s: %w", fullRef, err)
	}

	var idx remoteIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return remoteDigestInfo{}, fmt.Errorf("parse index for %s: %w", fullRef, err)
	}

	for _, m := range idx.Manifests {
		if m.Platform != nil && m.Platform.OS == runtime.GOOS && m.Platform.Architecture == runtime.GOARCH {
			info.Child = m.Digest
			return info, nil
		}
	}
	if len(idx.Manifests) > 0 {
		info.Child = idx.Manifests[0].Digest
	}
	return info, nil
}

// isIndexMediaType reports whether a media type is a multi-arch image index
// (OCI index or Docker manifest list).
func isIndexMediaType(mt string) bool {
	return mt == "application/vnd.oci.image.index.v1+json" ||
		mt == "application/vnd.docker.distribution.manifest.list.v2+json"
}

// remoteIndex is the minimal JSON shape of a multi-arch image index.
type remoteIndex struct {
	MediaType string `json:"mediaType"`
	Manifests []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Platform  *struct {
			Architecture string `json:"architecture"`
			OS           string `json:"os"`
		} `json:"platform"`
	} `json:"manifests"`
}

// registryCreds is the on-disk format for a registry-credentials secret.
type registryCreds struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// authenticatedResolver creates a containerd Docker resolver that
// authenticates with username/password read from the referenced qm secret.
func (c *ContainerdClient) authenticatedResolver(ctx context.Context, auth *types.RegistryAuth) (remotes.Resolver, error) {
	if auth == nil || auth.SecretRef == "" || c.secrets == nil {
		return nil, fmt.Errorf("no registry auth configured")
	}

	secretData, err := c.secrets.Resolve(auth.SecretRef, auth.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("read secret %q: %w", auth.SecretRef, err)
	}

	var creds registryCreds
	if err := json.Unmarshal(secretData.Content, &creds); err != nil {
		return nil, fmt.Errorf("secret %q must be JSON with username and password keys: %w", auth.SecretRef, err)
	}
	if creds.Username == "" || creds.Password == "" {
		return nil, fmt.Errorf("secret %q: username and password are required", auth.SecretRef)
	}

	// Build an OAuth/Docker token authorizer with basic-auth fallback.
	authorizer := docker.NewDockerAuthorizer(
		docker.WithAuthClient(http.DefaultClient),
		docker.WithAuthCreds(func(host string) (string, string, error) {
			return creds.Username, creds.Password, nil
		}),
	)

	resolver := docker.NewResolver(docker.ResolverOptions{
		Hosts: docker.ConfigureDefaultRegistries(
			docker.WithClient(http.DefaultClient),
			docker.WithAuthorizer(authorizer),
		),
	})

	return resolver, nil
}

// qualifyImageRef adds docker.io/ prefix and :latest tag if missing.
func qualifyImageRef(ref string) string {
	parts := strings.SplitN(ref, "/", 3)
	if len(parts) >= 2 && (strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":")) {
		return ref
	}
	if len(parts) == 1 {
		if !strings.Contains(ref, ":") {
			return "docker.io/library/" + ref + ":latest"
		}
		return "docker.io/library/" + ref
	}
	if !strings.Contains(ref, ":") {
		return "docker.io/" + ref + ":latest"
	}
	return "docker.io/" + ref
}

// CreateContainer creates a new container based on the service specification.
func (c *ContainerdClient) CreateContainer(ctx context.Context, svc types.Service) (string, error) {
	ctx = c.withNamespace(ctx)
	log.Printf("Creating container: %s", svc.Name)

	image, err := c.client.GetImage(ctx, svc.Image)
	if err != nil {
		return "", fmt.Errorf("failed to get image for container %s: %w", svc.Name, err)
	}

	// Generate the OCI Spec
	specOpts := []oci.SpecOpts{
		oci.WithImageConfig(image),
	}

	// If the service specifies a command, override the image's entrypoint.
	if len(svc.Command) > 0 {
		specOpts = append(specOpts, oci.WithProcessArgs(svc.Command...))
	}

	// ── 0. Network profile routing ─────────────────────────────────
	//    public   (or empty) → host networking
	//    internal            → own netns, bridge, no host ports exposed
	//    vpn                 → own netns, bridge, CAP_NET_ADMIN, optional VPN policy routing
	netProfile := strings.ToLower(svc.Network)
	useHostNet := true
	switch netProfile {
	case "internal", "vpn":
		useHostNet = false
	}

	if useHostNet {
		specOpts = append(specOpts, oci.WithHostNamespace(specs.NetworkNamespace))
	}
	if netProfile == "vpn" {
		specOpts = append(specOpts, oci.WithAddedCapabilities([]string{"CAP_NET_ADMIN"}))
	}

	// ── 1. Add Environment Variables ───────────────────────────────
	var envVars []string
	for _, env := range svc.Env {
		resolved := false
		if env.ValueFrom != nil {
			if env.ValueFrom.SecretRef != "" && c.secrets != nil {
				sd, err := c.secrets.Resolve(env.Name, env.ValueFrom.SecretRef)
				if err == nil {
					envVars = append(envVars, fmt.Sprintf("%s=%s", env.Name, string(sd.Content)))
					resolved = true
					log.Printf("Injected secret %s → env %s for container %s", env.ValueFrom.SecretRef, env.Name, svc.Name)
				} else {
					log.Printf("Warning: failed to resolve secret %s for %s: %v", env.ValueFrom.SecretRef, svc.Name, err)
				}
			}

			if !resolved && env.ValueFrom.ConfigMapRef != "" && c.configMgr != nil {
				key := env.ValueFrom.Key
				if key == "" {
					key = env.Name
				}
				val, err := c.configMgr.ResolveConfigMap(env.ValueFrom.ConfigMapRef, key)
				if err == nil {
					envVars = append(envVars, fmt.Sprintf("%s=%s", env.Name, val))
					resolved = true
					log.Printf("ConfigMap %s/%s → env %s=%s for container %s", env.ValueFrom.ConfigMapRef, key, env.Name, val, svc.Name)
				} else {
					log.Printf("ConfigMap %s/%s not resolved for %s: %v", env.ValueFrom.ConfigMapRef, key, svc.Name, err)
				}
			}
		}

		if !resolved && env.Value != "" {
			envVars = append(envVars, fmt.Sprintf("%s=%s", env.Name, env.Value))
		}
	}
	if len(envVars) > 0 {
		specOpts = append(specOpts, oci.WithEnv(envVars))
	}

	// Mount cleanups — declared early so configmap volumes can reference them.
	var secretCleanup func()
	var configMapCleanups []func()

	// ── 2. Add Volume Mounts ───────────────────────────────────────
	for _, vol := range svc.Volumes {
		if vol.Type == "configmap" && vol.ConfigMap != nil && c.configMgr != nil {
			mountDir, cleanup, err := c.prepareConfigMapMount(vol)
			if err != nil {
				if secretCleanup != nil {
					secretCleanup()
				}
				for _, c := range configMapCleanups {
					c()
				}
				return "", fmt.Errorf("configmap volume %s: %w", vol.ConfigMap.Name, err)
			}
			configMapCleanups = append(configMapCleanups, cleanup)

			specOpts = append(specOpts, oci.WithMounts([]specs.Mount{
				{
					Type:        "bind",
					Source:      mountDir,
					Destination: vol.Target,
					Options:     []string{"bind", "ro"},
				},
			}))
		} else {
			mountOpt := "rw"
			if vol.ReadOnly {
				mountOpt = "ro"
			}
			specOpts = append(specOpts, oci.WithMounts([]specs.Mount{
				{
					Type:        vol.Type,
					Source:      vol.Source,
					Destination: vol.Target,
					Options:     []string{"bind", mountOpt},
				},
			}))
		}
	}

	// ── 3. Set User ────────────────────────────────────────────────
	if svc.User != "" {
		specOpts = append(specOpts, oci.WithUser(svc.User))
	}

	// ── 4. Inject Secrets ──────────────────────────────────────────
	if c.secrets != nil && len(svc.Secrets) > 0 {
		secretRefs := make([]secrets.SecretRef, len(svc.Secrets))
		for i, s := range svc.Secrets {
			secretRefs[i] = secrets.SecretRef{Name: s.Name, SecretRef: s.SecretRef}
		}
		mountDir, cleanup, err := c.secrets.PrepareMountDir(secretRefs)
		if err != nil {
			for _, c := range configMapCleanups {
				c()
			}
			return "", fmt.Errorf("failed to prepare secrets for %s: %w", svc.Name, err)
		}
		secretCleanup = cleanup // stored after container creation succeeds

		specOpts = append(specOpts, oci.WithMounts([]specs.Mount{
			{
				Type:        "bind",
				Source:      mountDir,
				Destination: "/run/secrets",
				Options:     []string{"bind", "ro"},
			},
		}))
		log.Printf("Injected %d secret(s) for container %s", len(svc.Secrets), svc.Name)
	}

	// ── 4.5. Inject GPU resources ──────────────────────────────────
	if c.hwDetect != nil && svc.Resources != nil && svc.Resources.GPU != nil {
		gpuType := svc.Resources.GPU.Type
		if gpuType == "" || gpuType == "nvidia" {
			if env := c.hwDetect.NVIDIARequiredEnv(); len(env) > 0 {
				specOpts = append(specOpts, oci.WithEnv(env))
			}
			var deviceMounts []specs.Mount
			for _, dev := range c.hwDetect.NVIDIARequiredDevices() {
				deviceMounts = append(deviceMounts, specs.Mount{
					Type:        "bind",
					Source:      dev,
					Destination: dev,
					Options:     []string{"bind", "ro"},
				})
			}
			specOpts = append(specOpts, oci.WithMounts(deviceMounts))
			log.Printf("Injected %d NVIDIA device(s) for container %s", len(deviceMounts), svc.Name)
		}
	}

	// ── 5. Network: set up non-host networking via NetManager ──────
	//    The NetManager handles bridge, IPAM, DNS, port forwarding, and
	//    VPN policy routing.  The CRI client only wires in the namespace
	//    and bind-mounts the DNS resolver.
	var preparedNs string
	var gatewayIP string // stored as label for staleness detection
	if !useHostNet {
		if c.netMgr == nil {
			return "", fmt.Errorf("network profile %q requires NetManager but none is configured", netProfile)
		}
		// Resolve VPN gateway (if any) for policy routing.
		vpnGateway := resolveVPNGateway(c.netMgr, netProfile, svc.DependsOn)
		netInfo, err := c.netMgr.Attach(svc.Name, netProfile, vpnGateway)
		if err != nil {
			return "", fmt.Errorf("network attach for %s: %w", svc.Name, err)
		}
		preparedNs = netInfo.NSPath

		// Record the gateway's IP so the reconciler can detect staleness
		// if the gateway restarts and gets a new IP.
		if vpnGateway != "" {
			if gwIP := c.netMgr.LookupIP(vpnGateway); gwIP != nil {
				gatewayIP = gwIP.String()
			}
		}

		// Port forwarding via DNAT.
		if len(svc.Ports) > 0 && netInfo.IP != nil {
			c.netMgr.ExposePorts(svc.Name, netInfo.IP, svc.Ports)
		}
	}

	if preparedNs != "" {
		specOpts = append(specOpts, withNetworkNamespace(preparedNs))
	}

	// Bind-mount the shared resolv.conf for ALL containers so they resolve
	// bridge hostnames via the in-process DNS forwarder.  This fixes DNS for
	// host-networked containers which otherwise use the LAN router's DNS.
	resolvPath := "/var/lib/quartermaster/resolv.conf"
	specOpts = append(specOpts, oci.WithMounts([]specs.Mount{
		{
			Type:        "bind",
			Source:      resolvPath,
			Destination: "/etc/resolv.conf",
			Options:     []string{"bind", "ro"},
		},
	}))

	// Mount generated hosts file for inter-container name resolution.
	hostsPath := "/var/lib/quartermaster/caddy/hosts"
	if _, err := os.Stat(hostsPath); err == nil {
		specOpts = append(specOpts, oci.WithMounts([]specs.Mount{
			{
				Type:        "bind",
				Source:      hostsPath,
				Destination: "/etc/hosts",
				Options:     []string{"bind", "ro"},
			},
		}))
	}

	labels := map[string]string{
		"quartermaster.name":        svc.Name,
		"quartermaster.config-hash": svc.ConfigHash,
	}
	if gatewayIP != "" {
		labels["quartermaster.gateway-ip"] = gatewayIP
	}

	// Use a short random suffix to prevent "task already exists" collisions
	// when a container is deleted and recreated before containerd cleans up.
	containerName := svc.Name + "-" + randomSuffix(6)

	container, err := c.client.NewContainer(
		ctx,
		containerName,
		containerd.WithNewSnapshot(containerName+"-snapshot", image),
		containerd.WithNewSpec(specOpts...),
		containerd.WithContainerLabels(labels),
	)
	if err != nil {
		if secretCleanup != nil {
			secretCleanup()
		}
		for _, cleanup := range configMapCleanups {
			cleanup()
		}
		// Attach already created a netns/veth/DNAT for this service; without
		// a container to own them they would leak.
		if !useHostNet && c.netMgr != nil {
			c.netMgr.Detach(svc.Name, netProfile)
		}
		return "", fmt.Errorf("failed to create container %s: %w", svc.Name, err)
	}

	// Store secret and configmap mount cleanups for when the container is deleted.
	if secretCleanup != nil || len(configMapCleanups) > 0 {
		c.setMountCleanup(container.ID(), func() {
			if secretCleanup != nil {
				secretCleanup()
			}
			for _, cleanup := range configMapCleanups {
				cleanup()
			}
		})
	}

	return container.ID(), nil
}

// resolveVPNGateway determines the VPN gateway name for a service that
// should route egress through a VPN.  Uses the NetManager's IP tracking
// to check if the dependency is already running.
func resolveVPNGateway(nm network.NetManager, netProfile string, dependsOn []string) string {
	if netProfile != "vpn" {
		return ""
	}

	for _, dep := range dependsOn {
		if ip := nm.LookupIP(dep); ip != nil {
			log.Printf("VPN gateway %s found at %s", dep, ip)
			return dep
		}
	}
	log.Printf("VPN gateway not found among deps %v (LookupIP returned nil)", dependsOn)
	return ""
}

// StartContainer starts a task for the container.
// prepareConfigMapMount creates a temporary directory containing all keys
// from a ConfigMap as individual files, and returns the directory path along
// with a cleanup function that removes it.
func (c *ContainerdClient) prepareConfigMapMount(vol types.Volume) (string, func(), error) {
	data, err := c.configMgr.ListConfigMapKeys(vol.ConfigMap.Name)
	if err != nil {
		return "", nil, fmt.Errorf("configmap %q: %w", vol.ConfigMap.Name, err)
	}

	dir, err := os.MkdirTemp("", "quartermaster-configmap-")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create configmap tmp dir: %w", err)
	}

	cleanup := func() { os.RemoveAll(dir) }

	for key, value := range data {
		if !safeMountName(key) {
			cleanup()
			return "", nil, fmt.Errorf("configmap %q: unsafe key %q", vol.ConfigMap.Name, key)
		}
		if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0444); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("failed to write configmap key %q: %w", key, err)
		}
	}

	return dir, cleanup, nil
}

func (c *ContainerdClient) StartContainer(ctx context.Context, containerID string) error {
	ctx = c.withNamespace(ctx)
	log.Printf("Starting container: %s", containerID)

	container, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return fmt.Errorf("failed to load container %s: %w", containerID, err)
	}

	rb := c.logs.get(containerID)
	var logWriter io.Writer = rb
	var logFile io.Closer

	// Also persist logs to a size-bounded file so they survive daemon restarts
	// without growing without limit.  0600: output can contain credentials.
	if c.logDir != "" {
		logPath := filepath.Join(c.logDir, containerID+".log")
		lf, lfErr := newRotatingLog(logPath, defaultLogMaxBytes, defaultLogMaxFiles)
		if lfErr != nil {
			log.Printf("Warning: cannot open log file %s: %v", logPath, lfErr)
		} else {
			logFile = lf
			logWriter = io.MultiWriter(rb, lf)
		}
	}

	// Close the log handle on any failure path so it is never leaked.  On
	// success it is tracked and closed by DeleteContainer.
	closeLog := func() {
		if logFile != nil {
			logFile.Close()
		}
	}

	task, err := container.NewTask(ctx, cio.NewCreator(cio.WithStreams(
		nil,
		logWriter,
		logWriter,
	)))
	if err != nil {
		// If a stale task from a previous run still exists, clean it up and retry.
		if strings.Contains(err.Error(), "already exists") {
			log.Printf("Stale task for %s, cleaning up...", containerID)
			if existingTask, loadErr := container.Task(ctx, nil); loadErr == nil {
				// Force-kill and delete the stale task.
				if _, delErr := existingTask.Delete(ctx, containerd.WithProcessKill); delErr != nil {
					log.Printf("Warning: stale task delete for %s failed: %v", containerID, delErr)
				}
			}
			// Retry once.
			time.Sleep(1 * time.Second)
			task, err = container.NewTask(ctx, cio.NewCreator(cio.WithStreams(
				nil,
				logWriter,
				logWriter,
			)))
			if err != nil {
				closeLog()
				return fmt.Errorf("failed to create task for container %s (after cleanup): %w", containerID, err)
			}
		} else {
			closeLog()
			return fmt.Errorf("failed to create task for container %s: %w", containerID, err)
		}
	}

	if err := task.Start(ctx); err != nil {
		closeLog()
		return fmt.Errorf("failed to start task for container %s: %w", containerID, err)
	}

	if logFile != nil {
		c.setLogFile(containerID, logFile)
	}
	return nil
}

// GetContainerPID returns the PID of the container's main task.
func (c *ContainerdClient) GetContainerPID(ctx context.Context, containerID string) (uint32, error) {
	ctx = c.withNamespace(ctx)

	container, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return 0, fmt.Errorf("failed to load container %s: %w", containerID, err)
	}

	task, err := container.Task(ctx, nil)
	if err != nil {
		return 0, nil
	}

	return task.Pid(), nil
}

// ContainerLogs returns the trailing logs for a running container.
func (c *ContainerdClient) ContainerLogs(ctx context.Context, containerID string, tail string) (string, error) {
	nscCtx := c.withNamespace(ctx)
	container, err := c.client.LoadContainer(nscCtx, containerID)
	if err != nil {
		return "", fmt.Errorf("failed to load container %s: %w", containerID, err)
	}

	task, err := container.Task(nscCtx, nil)
	if err != nil {
		return "", fmt.Errorf("container %s has no running task: %w", containerID, err)
	}
	_ = task

	var n int
	if _, scanErr := fmt.Sscanf(tail, "%d", &n); scanErr != nil || n <= 0 {
		n = 4096
	}

	rb := c.logs.get(containerID)
	if buf := rb.String(); len(buf) > 0 {
		if tail == "all" || tail == "" {
			return buf, nil
		}
		return rb.TailBytes(n), nil
	}

	// Fall back to log file if ring buffer is empty (container was started
	// before log capture was enabled or daemon was restarted).
	if c.logDir != "" {
		logPath := filepath.Join(c.logDir, containerID+".log")
		if data, fileErr := os.ReadFile(logPath); fileErr == nil && len(data) > 0 {
			content := string(data)
			if tail == "all" || tail == "" {
				return content, nil
			}
			if n < len(content) {
				return content[len(content)-n:], nil
			}
			return content, nil
		}
	}

	return "(container was started before log capture was enabled — logs will appear after next restart)", nil
}

// ContainerStats returns CPU and memory usage for a running container
// via containerd's task.Metrics() gRPC call.
func (c *ContainerdClient) ContainerStats(ctx context.Context, containerID string) (*ContainerStats, error) {
	ctx = c.withNamespace(ctx)
	container, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("load container %s: %w", containerID, err)
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("get task for %s: %w", containerID, err)
	}
	metric, err := task.Metrics(ctx)
	if err != nil {
		return nil, fmt.Errorf("get metrics for %s: %w", containerID, err)
	}
	cpuSec, memBytes, memLimit := extractFromMetric(metric)
	return &ContainerStats{
		CPUUsageSeconds:  cpuSec,
		MemoryUsageBytes: memBytes,
		MemoryLimitBytes: memLimit,
	}, nil
}

// extractFromMetric unpacks the *anypb.Any Data field of a containerd
// *types.Metric into either cgroups v1 or v2 stats and returns the
// relevant CPU/memory fields.  Returns zeroes when Data is nil or
// unrecognised.  The cgroups proto types use gogo/protobuf rather than
// google.golang.org/protobuf, so we unmarshal the raw Value bytes.
func extractFromMetric(m *containerdtypes.Metric) (cpuSeconds float64, memBytes uint64, memLimit uint64) {
	data := m.GetData()
	if data == nil {
		return
	}

	// Try cgroups v1 first (still the default on most Debian kernels).
	var v1 cgroupsv1.Metrics
	if err := gogoproto.Unmarshal(data.Value, &v1); err == nil {
		if v1.CPU != nil && v1.CPU.Usage != nil {
			cpuSeconds = float64(v1.CPU.Usage.Total) / 1e9
		}
		if v1.Memory != nil && v1.Memory.Usage != nil {
			memBytes = v1.Memory.Usage.Usage
			memLimit = v1.Memory.Usage.Limit
		}
		return
	}

	// Try cgroups v2 (newer kernels, e.g. Fedora, Ubuntu 22.04+).
	var v2 cgroupsv2.Metrics
	if err := gogoproto.Unmarshal(data.Value, &v2); err == nil {
		if v2.CPU != nil {
			cpuSeconds = float64(v2.CPU.UsageUsec) / 1e6
		}
		if v2.Memory != nil {
			memBytes = v2.Memory.Anon
			memLimit = v2.Memory.UsageLimit
		}
		return
	}

	return
}

// StopContainer stops the running task for the container.
func (c *ContainerdClient) StopContainer(ctx context.Context, containerID string) error {
	ctx = c.withNamespace(ctx)
	log.Printf("Stopping container: %s", containerID)

	container, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return fmt.Errorf("failed to load container %s: %w", containerID, err)
	}

	task, err := container.Task(ctx, nil)
	if err != nil {
		return nil
	}

	if err := task.Kill(ctx, 15); err != nil {
		log.Printf("Warning: SIGTERM failed for %s: %v", containerID, err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	exitStatusC, err := task.Wait(waitCtx)
	if err != nil {
		if waitCtx.Err() == context.DeadlineExceeded {
			log.Printf("Container %s did not stop after SIGTERM, sending SIGKILL...", containerID)
			if err := task.Kill(ctx, 9); err != nil {
				return fmt.Errorf("failed to kill task %s with SIGKILL: %w", containerID, err)
			}

			killWaitCtx, killCancel := context.WithTimeout(ctx, 5*time.Second)
			defer killCancel()

			exitStatusC, err = task.Wait(killWaitCtx)
			if err != nil {
				return fmt.Errorf("failed to wait for task %s after SIGKILL: %w", containerID, err)
			}
			<-exitStatusC
		} else {
			return fmt.Errorf("failed to wait for task %s: %w", containerID, err)
		}
	} else {
		<-exitStatusC
	}

	time.Sleep(1 * time.Second)

	var lastErr error
	for i := 0; i < 10; i++ {
		if _, err := task.Delete(ctx); err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "running") {
				log.Printf("Warning: task %s still reported as running, sending extra SIGKILL...", containerID)
				_ = task.Kill(ctx, 9)
			}
			log.Printf("Warning: attempt %d to delete task %s failed: %v", i+1, containerID, err)
			time.Sleep(2 * time.Second)
			continue
		}
		lastErr = nil
		break
	}

	if lastErr != nil {
		return fmt.Errorf("failed to delete task %s after retries: %w", containerID, lastErr)
	}

	return nil
}

// DeleteContainer removes the container and its resources.
func (c *ContainerdClient) DeleteContainer(ctx context.Context, containerID string) error {
	c.logs.remove(containerID)
	// Close the persistent log handle only after the task has been stopped
	// (below).  Closing it while the container still runs makes the cio writer
	// drop the file and close the container's stdout read end mid-shutdown.
	defer c.closeLogFile(containerID)

	// Clean up any secret/ConfigMap tmp directories.
	if cleanup, ok := c.takeMountCleanup(containerID); ok {
		cleanup()
	}

	ctx = c.withNamespace(ctx)
	log.Printf("Deleting container: %s", containerID)

	container, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		// Idempotent: an already-removed container is a successful delete.
		if errdefs.IsNotFound(err) {
			log.Printf("Container %s already removed", containerID)
			return nil
		}
		return fmt.Errorf("failed to load container %s: %w", containerID, err)
	}

	if err := c.StopContainer(ctx, containerID); err != nil {
		log.Printf("Warning: stop failed during delete for %s: %v", containerID, err)
	}

	if err := container.Delete(ctx, containerd.WithSnapshotCleanup); err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to delete container %s: %w", containerID, err)
	}

	return nil
}

// ListContainers returns a list of currently running containers.
func (c *ContainerdClient) ListContainers(ctx context.Context) ([]ContainerInfo, error) {
	ctx = c.withNamespace(ctx)
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	var infos []ContainerInfo
	for _, container := range containers {
		info, err := container.Info(ctx)
		if err != nil {
			continue
		}

		image, err := container.Image(ctx)
		imageName := ""
		if err == nil {
			imageName = image.Name()
		}

		// Check if the task is actually running.
		// Pid() alone is insufficient — containerd returns the last known
		// pid even for stopped tasks.  We must verify Status == Running.
		running := false
		var pid uint32
		if task, err := container.Task(ctx, nil); err == nil {
			pid = task.Pid()
			if status, statusErr := task.Status(ctx); statusErr == nil {
				running = status.Status == containerd.Running
			}
		}

		infos = append(infos, ContainerInfo{
			ID:         container.ID(),
			Name:       info.Labels["quartermaster.name"],
			Image:      imageName,
			ConfigHash: info.Labels["quartermaster.config-hash"],
			Running:    running,
			PID:        pid,
			GatewayIP:  info.Labels["quartermaster.gateway-ip"],
		})
	}

	for i := range infos {
		if infos[i].Name == "" {
			infos[i].Name = infos[i].ID
		}
	}

	return infos, nil
}

// withNetworkNamespace is an OCI spec option that points the container's
// network namespace at a pre-created named netns (via /var/run/netns/...).
func withNetworkNamespace(path string) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
		for i := range s.Linux.Namespaces {
			if s.Linux.Namespaces[i].Type == specs.NetworkNamespace {
				s.Linux.Namespaces[i].Path = path
				return nil
			}
		}
		s.Linux.Namespaces = append(s.Linux.Namespaces, specs.LinuxNamespace{
			Type: specs.NetworkNamespace,
			Path: path,
		})
		return nil
	}
}

// parseSize converts a human-readable size string like "10MB" to bytes.
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	multiplier := int64(1)
	switch {
	case strings.HasSuffix(s, "GB"):
		multiplier = 1024 * 1024 * 1024
		s = strings.TrimSuffix(s, "GB")
	case strings.HasSuffix(s, "MB"):
		multiplier = 1024 * 1024
		s = strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "KB"):
		multiplier = 1024
		s = strings.TrimSuffix(s, "KB")
	case strings.HasSuffix(s, "B"):
		s = strings.TrimSuffix(s, "B")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size: %q", s)
	}
	return n * multiplier, nil
}

// randomSuffix returns a short hex string from crypto/rand for unique container names.
func randomSuffix(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano()%100000)
	}
	return hex.EncodeToString(b)[:n]
}
