// Package reconciler is the core control loop that synchronizes desired state
// (from Git or local YAML) with actual state (containerd containers).  It
// follows the observe→diff→act pattern with topological ordering for startup
// dependencies, config hashing for change detection, and LKG rollback on failure.
package reconciler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"quartermaster/pkg/config"
	"quartermaster/pkg/cri"
	"quartermaster/pkg/ingress"
	"quartermaster/pkg/network"
	"quartermaster/pkg/types"
)

// Reconciler is the core engine that synchronizes the actual state with the desired state.
type Reconciler struct {
	containerClient cri.ContainerClient
	configManager   *config.ConfigManager
	netMgr          network.NetManager

	ingressDomain  string
	ingressTLS     string
	ingressExclude map[string]bool

	// serviceProfiles tracks the network profile of each created service
	// so Detach can be called on deletion.
	serviceProfiles map[string]string
}

// NewReconciler creates a new instance of the Reconciler.
func NewReconciler(cc cri.ContainerClient, cm *config.ConfigManager) *Reconciler {
	return &Reconciler{
		containerClient: cc,
		configManager:   cm,
		serviceProfiles: make(map[string]string),
	}
}

// SetNetManager attaches a network manager for bridge/IPAM/VPN routing.
func (r *Reconciler) SetNetManager(nm network.NetManager) {
	r.netMgr = nm
}

// SetIngressConfig sets the domain and TLS mode for Caddy ingress generation.
func (r *Reconciler) SetIngressConfig(domain, tlsMode string, exclude []string) {
	r.ingressDomain = domain
	r.ingressTLS = tlsMode
	r.ingressExclude = make(map[string]bool, len(exclude))
	for _, s := range exclude {
		r.ingressExclude[s] = true
	}
}

// Reconcile performs a single reconciliation pass using a config file path.
func (r *Reconciler) Reconcile(ctx context.Context, configPath string) error {
	stack, err := r.configManager.LoadStack(configPath)
	if err != nil {
		return fmt.Errorf("failed to load desired state: %w", err)
	}
	return r.ReconcileStack(ctx, stack)
}

// ReconcileStack performs a single reconciliation pass from a pre-loaded Stack.
func (r *Reconciler) ReconcileStack(ctx context.Context, stack *types.Stack) error {
	log.Println("Starting reconciliation pass...")

	var errs []error

	// 1. Fetch Actual State
	actualContainers, err := r.containerClient.ListContainers(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch actual state: %w", err)
	}

	// Map actual containers by Name for easy lookup
	actualMap := make(map[string]cri.ContainerInfo)
	for _, c := range actualContainers {
		actualMap[c.Name] = c
	}

	// Map desired services by Name for easy lookup
	desiredMap := make(map[string]types.Service)
	for i, s := range stack.Spec.Services {
		stack.Spec.Services[i].ConfigHash = serviceConfigHash(&s)
		desiredMap[s.Name] = stack.Spec.Services[i]
	}

	// 2. Track running bridge IPs for VPN gateway resolution.
	//    The NetManager owns IP allocation; we read from it.
	runningBridgeIPs := make(map[string]string)
	if r.netMgr != nil {
		for name := range actualMap {
			if ip := r.netMgr.LookupIP(name); ip != nil {
				runningBridgeIPs[name] = ip.String()
			}
		}
	}

	// 3. Reconcile: Add or Update (in dependency order).
	ordered := topologicalSort(stack.Spec.Services)

	for _, svc := range ordered {
		actual, exists := actualMap[svc.Name]

		// Bug 2 fix: container exists but task is dead → treat as missing.
		if exists && !actual.Running {
			log.Printf("Service %s has a dead task (pid=%d). Recreating...", svc.Name, actual.PID)
			if err := r.runDeleteFlow(ctx, actual.ID, svc.Name); err != nil {
				log.Printf("Error cleaning up dead container %s: %v", svc.Name, err)
				errs = append(errs, fmt.Errorf("cleanup dead %s: %w", svc.Name, err))
			}
			exists = false
		}

		if !exists {
			// Service is missing -> Create it.  Detach any stale
			// network resources first (veth, DNAT rules) in case a
			// previous container was deleted without proper teardown.
			// Always attempt detach — the function checks defensively.
			if r.netMgr != nil {
				prevProfile := r.serviceProfiles[svc.Name]
				r.netMgr.Detach(svc.Name, prevProfile)
				delete(r.serviceProfiles, svc.Name)
			}
			log.Printf("Service %s is missing. Creating...", svc.Name)
			if _, err := r.runCreateFlow(ctx, svc, runningBridgeIPs, desiredMap); err != nil {
				log.Printf("Error creating service %s: %v", svc.Name, err)
				errs = append(errs, fmt.Errorf("create %s: %w", svc.Name, err))
				continue
			}
			profile := network.NormaliseProfile(svc.Network)
			r.serviceProfiles[svc.Name] = string(profile)
			if r.netMgr != nil && profile != network.ProfilePublic {
				if ip := r.netMgr.LookupIP(svc.Name); ip != nil {
					runningBridgeIPs[svc.Name] = ip.String()
				}
			}
		} else {
			needsUpdate := actual.ConfigHash != svc.ConfigHash

			// Step 4: if the VPN gateway IP changed, live-update routes and DNS
			// instead of recreating containers.  The fwmark routing (Step 3)
			// and central DNS (Step 2) make this possible.
			if !needsUpdate && r.netMgr != nil {
				if gwName, newIP := getStaleGatewayInfo(r.netMgr, svc, actual); gwName != "" && newIP != nil {
					log.Printf("Service %s has stale VPN gateway IP (was %s, now %s). Live-updating routes and DNS...",
						svc.Name, actual.GatewayIP, newIP.String())

					// Update the DNS forwarder's cached gluetun IP
					r.netMgr.UpdateDNSGateway(gwName, newIP)

					// Replace the shared fwmark table 100 default route on the host
					if err := r.netMgr.UpdateGatewayRoute(newIP.String()); err != nil {
						log.Printf("Warning: failed to update gateway route for %s: %v", gwName, err)
					}

					// Refresh this container's netns policy route (table 100)
					// so its egress points at the live gateway — the host-side
					// fwmark route alone leaves the per-netns default pointing
					// at the dead gateway (EHOSTUNREACH).
					short := network.ShortName(svc.Name)
					if err := r.netMgr.UpdateVPNRoute("qm-"+short, newIP.String(), "veth-c-"+short); err != nil {
						log.Printf("Warning: failed to update VPN route for %s: %v", svc.Name, err)
					}

					// Re-apply the gateway's FORWARD + MASQUERADE rules (handled
					// async by ConfigureVPNGateway — already triggered on gateway restart)

					// Do NOT set needsUpdate = true — no container recreate needed
				}
			}

			if needsUpdate {
				log.Printf("Service %s config changed (hash: %s -> %s). Updating...",
					svc.Name, shortHash(actual.ConfigHash), shortHash(svc.ConfigHash))
				if err := r.runUpdateFlow(ctx, actual.ID, svc); err != nil {
					log.Printf("Error updating service %s: %v", svc.Name, err)
					errs = append(errs, fmt.Errorf("update %s: %w", svc.Name, err))
				}
			} else {
				log.Printf("Service %s is already running (no changes detected).", svc.Name)
				// Re-apply DNAT rules in case they were lost (e.g. firewall
				// flush, daemon restart, or stale clean-up race).
				if r.netMgr != nil && len(svc.Ports) > 0 {
					ipStr := runningBridgeIPs[svc.Name]
					if ipStr != "" {
						r.netMgr.ExposePorts(svc.Name, net.ParseIP(ipStr), svc.Ports)
					}
				}
			}
		}
	}

	// 4. Reconcile: Remove
	for name, actual := range actualMap {
		if _, exists := desiredMap[name]; !exists {
			log.Printf("Service %s is no longer in manifest. Removing...", name)
			if err := r.runDeleteFlow(ctx, actual.ID, name); err != nil {
				log.Printf("Error removing service %s: %v", name, err)
				errs = append(errs, fmt.Errorf("remove %s: %w", name, err))
				continue
			}
		}
	}

	log.Println("Reconciliation pass complete.")

	// Regenerate ingress config after updates so IPs reflect current state.
	r.regenerateIngress(desiredMap)

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (r *Reconciler) runCreateFlow(ctx context.Context, svc types.Service, runningBridgeIPs map[string]string, desiredMap map[string]types.Service) (string, error) {
	// Determine if this VPN service is a gateway (no running VPN dep).
	isVPNGateway := false
	if r.netMgr != nil && network.NormaliseProfile(svc.Network) == network.ProfileVPN {
		isVPNGateway = true
		for _, dep := range svc.DependsOn {
			if _, ok := runningBridgeIPs[dep]; ok {
				isVPNGateway = false
				break
			}
		}
	}

	// 1. Pull Image
	fullImage, err := r.containerClient.PullImage(ctx, svc.Image, svc.RegistryAuth)
	if err != nil {
		return "", fmt.Errorf("pull failed: %w", err)
	}
	svc.Image = fullImage

	// 2. Create Container (netMgr.Attach happens inside)
	containerID, err := r.containerClient.CreateContainer(ctx, svc)
	if err != nil {
		return "", fmt.Errorf("create failed: %w", err)
	}

	// 3. Start Container
	if err := r.containerClient.StartContainer(ctx, containerID); err != nil {
		// Roll back the created container and its network resources so a
		// failed start does not leave orphans behind.  Use a fresh, detached
		// context so cleanup still runs if the reconcile deadline is already
		// exhausted.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		if delErr := r.runDeleteFlow(cleanupCtx, containerID, svc.Name); delErr != nil {
			log.Printf("Warning: cleanup after failed start of %s: %v", svc.Name, delErr)
		}
		cancel()
		return "", fmt.Errorf("start failed: %w", err)
	}

	// 4. Configure VPN gateway to forward bridge traffic (after startup,
	//    so the gateway's own firewall/tunnel are initialised).
	if isVPNGateway && r.netMgr != nil {
		if err := r.netMgr.ConfigureVPNGateway(svc.Name); err != nil {
			log.Printf("Warning: configure VPN gateway %s: %v", svc.Name, err)
		}
	}

	return containerID, nil
}

func (r *Reconciler) runDeleteFlow(ctx context.Context, containerID, name string) error {
	// Always attempt network detach — Detach checks defensively for
	// resources (netns, bridge IP, DNAT rules) regardless of profile.
	// This handles the case where serviceProfiles is empty after a
	// daemon restart or a profile changed between create and delete.
	if r.netMgr != nil {
		profile := r.serviceProfiles[name]
		r.netMgr.Detach(name, profile)
		delete(r.serviceProfiles, name)
	}
	return r.containerClient.DeleteContainer(ctx, containerID)
}

// runUpdateFlow stops and deletes the old container, then creates a new one.
// When svc.RollingUpdate is true the new container is created and health-checked
// first, avoiding downtime.
func (r *Reconciler) runUpdateFlow(ctx context.Context, oldContainerID string, svc types.Service) error {
	if svc.RollingUpdate {
		return r.runRollingUpdateFlow(ctx, oldContainerID, svc)
	}

	log.Printf("Updating service %s: removing old container %s", svc.Name, oldContainerID)

	if err := r.runDeleteFlow(ctx, oldContainerID, svc.Name); err != nil {
		return fmt.Errorf("failed to delete old container: %w", err)
	}

	_, err := r.runCreateFlow(ctx, svc, nil, nil)
	return err
}

// runRollingUpdateFlow creates a new container, waits for it to become healthy,
// then gracefully stops and deletes the old container — zero-downtime deploys.
func (r *Reconciler) runRollingUpdateFlow(ctx context.Context, oldContainerID string, svc types.Service) error {
	log.Printf("Rolling update for %s: creating replacement before stopping old container %s",
		svc.Name, oldContainerID)

	// ── 1. Create and start the replacement ──────────────────────────
	newID, err := r.runCreateFlow(ctx, svc, nil, nil)
	if err != nil {
		return fmt.Errorf("rolling update: failed to create replacement for %s: %w", svc.Name, err)
	}
	log.Printf("Rolling update: replacement %s (%s) created — waiting for health check", svc.Name, newID)

	// ── 2. Wait for new container to pass health check ────────────────
	healthy := r.waitForHealthy(ctx, newID, svc)
	if !healthy {
		log.Printf("Rolling update for %s: replacement did not pass health check — cleaning up", svc.Name)
		if delErr := r.containerClient.DeleteContainer(ctx, newID); delErr != nil {
			log.Printf("Warning: cleanup of failed replacement %s failed: %v", newID, delErr)
		}
		// Detach any network resources allocated for the failed container.
		if r.netMgr != nil {
			r.netMgr.Detach(svc.Name, string(network.NormaliseProfile(svc.Network)))
		}
		return fmt.Errorf("rolling update: replacement container %s did not become healthy — keeping old container", svc.Name)
	}

	// ── 3. Graceful shutdown of old container ─────────────────────────
	log.Printf("Rolling update: replacement %s is healthy — stopping old container %s", svc.Name, oldContainerID)
	if err := r.containerClient.StopContainer(ctx, oldContainerID); err != nil {
		log.Printf("Warning: stop of old container %s failed: %v", oldContainerID, err)
	}

	// ── 4. Clean up old container and its network resources ───────────
	if err := r.runDeleteFlow(ctx, oldContainerID, svc.Name); err != nil {
		log.Printf("Warning: delete of old container %s failed: %v (replacement is running)", oldContainerID, err)
	}

	log.Printf("Rolling update for %s complete: %s replaces %s", svc.Name, newID, oldContainerID)
	return nil
}

// waitForHealthy polls the container until its health check passes or a
// timeout is reached.  Returns true if healthy, false on timeout or error.
func (r *Reconciler) waitForHealthy(ctx context.Context, containerID string, svc types.Service) bool {
	if svc.HealthCheck == nil {
		// No health check configured — give the container a startup grace
		// period (3s) then assume it's healthy.
		select {
		case <-ctx.Done():
			return false
		case <-time.After(3 * time.Second):
		}
		return true
	}

	// Parse the configured interval.
	checkInterval, err := time.ParseDuration(svc.HealthCheck.Interval)
	if err != nil || checkInterval <= 0 {
		checkInterval = 5 * time.Second
	}

	// Resolve the bridge IP of the new container.
	var bridgeIP string
	if r.netMgr != nil {
		if ip := r.netMgr.LookupIP(svc.Name); ip != nil {
			bridgeIP = ip.String()
		}
	}

	// Give the container time to start; first check after the interval.
	select {
	case <-ctx.Done():
		return false
	case <-time.After(2 * time.Second):
	}

	maxWait := 60 * time.Second
	deadline := time.After(maxWait)

	for {
		// Quick check: is the container's task still running?
		pid, pidErr := r.containerClient.GetContainerPID(ctx, containerID)
		if pidErr != nil || pid == 0 {
			log.Printf("Rolling update health check for %s: container is not running", svc.Name)
			return false
		}

		// Perform the actual health probe.
		result := probeHealth(svc, bridgeIP)
		if result {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-deadline:
			log.Printf("Rolling update health check for %s: timed out after %v", svc.Name, maxWait)
			return false
		case <-time.After(checkInterval):
			// continue polling
		}
	}
}

// RestartService stops and redeploys a single service, pulling the latest
// image.  If the service has RollingUpdate enabled the replacement is created
// before the old container is stopped.
func (r *Reconciler) RestartService(ctx context.Context, svc types.Service, oldContainerID string) error {
	// RestartService is called with a service loaded from the manifest, where
	// ConfigHash is not set (it is `yaml:"-"`). Recompute it so the recreated
	// container carries a real config-hash label; otherwise future manifest
	// changes for this service would never be detected as an update.
	svc.ConfigHash = serviceConfigHash(&svc)
	if svc.RollingUpdate {
		return r.runRollingUpdateFlow(ctx, oldContainerID, svc)
	}

	log.Printf("Restarting service %s (stop-delete-recreate)", svc.Name)
	if err := r.runDeleteFlow(ctx, oldContainerID, svc.Name); err != nil {
		return fmt.Errorf("restart %s: delete old container: %w", svc.Name, err)
	}
	_, err := r.runCreateFlow(ctx, svc, nil, nil)
	return err
}

// shortHash truncates a config hash for logging.  It tolerates short or empty
// hashes (e.g. containers created before the config-hash label existed or by
// another tool) instead of panicking on a slice out of range.
func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// serviceConfigHash computes a SHA256 hash of the service's mutable configuration fields.
func serviceConfigHash(svc *types.Service) string {
	payload := struct {
		Image          string
		Env            []types.EnvVar
		Ports          []types.Port
		Volumes        []types.Volume
		User           string
		Network        string
		Command        []string
		RestartPolicy  string
		GPU            string
		DependsOn      []string
		Secrets        []types.SecretRef
		Ingress        string
		IngressAuth    bool
		IngressAliases []string
	}{
		Image:         svc.Image,
		Env:           svc.Env,
		Ports:         svc.Ports,
		Volumes:       svc.Volumes,
		User:          svc.User,
		Network:       svc.Network,
		Command:       svc.Command,
		RestartPolicy: svc.RestartPolicy,
		DependsOn:     svc.DependsOn,
		Secrets:       svc.Secrets,
	}
	if svc.Resources != nil && svc.Resources.GPU != nil {
		payload.GPU = svc.Resources.GPU.Type
	}
	if svc.Ingress != nil {
		payload.Ingress = fmt.Sprintf("%s:%d", svc.Ingress.Host, svc.Ingress.Port)
		payload.IngressAuth = svc.Ingress.Auth
		payload.IngressAliases = svc.Ingress.Aliases
	}

	data, _ := json.Marshal(payload)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// getStaleGatewayInfo checks whether a VPN-dependent service's gateway IP
// has changed since the container was created.  Returns the gateway name
// and the current (new) IP if stale, or empty/nil if up-to-date.
func getStaleGatewayInfo(nm network.NetManager, svc types.Service, actual cri.ContainerInfo) (string, net.IP) {
	if nm == nil || actual.GatewayIP == "" {
		return "", nil
	}
	profile := network.NormaliseProfile(svc.Network)
	if profile != network.ProfileVPN {
		return "", nil
	}
	for _, dep := range svc.DependsOn {
		gwIP := nm.LookupIP(dep)
		if gwIP == nil {
			// Gateway not yet running — can't determine staleness.
			return "", nil
		}
		if gwIP.String() != actual.GatewayIP {
			log.Printf("VPN gateway %s IP changed: stored=%s current=%s",
				dep, actual.GatewayIP, gwIP.String())
			return dep, gwIP
		}
		return "", nil
	}
	return "", nil
}

// regenerateIngress rebuilds the Caddyfile and hosts file from all services
// that have ingress configured.
func (r *Reconciler) regenerateIngress(desiredMap map[string]types.Service) {
	if r.netMgr == nil {
		return
	}

	// Resolve Authelia's bridge IP once so protected sites get forward_auth
	// and the auth.<domain> site block is emitted even though Authelia has
	// no ingress of its own.
	authIP := ""
	if r.netMgr != nil {
		if ip := r.netMgr.LookupIP("authelia"); ip != nil {
			authIP = ip.String()
		}
	}

	var entries []ingress.ServiceEntry
	for _, svc := range desiredMap {
		if svc.Ingress == nil {
			continue
		}
		// Skip services on the ingress exclude list.
		if r.ingressExclude[svc.Ingress.Host] {
			continue
		}
		var ip net.IP
		if r.netMgr != nil {
			ip = r.netMgr.LookupIP(svc.Name)
		}
		// Public and host-networked services share the host namespace.
		// Use localhost so Caddy can reach them on the host port.
		if ip == nil && (svc.Network == "public" || svc.Network == "host") {
			ip = net.ParseIP("127.0.0.1")
		}
		if ip == nil {
			continue // no routeable address
		}
		entries = append(entries, ingress.ServiceEntry{
			Name:       svc.Name,
			IP:         ip,
			Ports:      svc.Ports,
			Ingress:    svc.Ingress,
			AutheliaIP: authIP,
		})
	}
	if len(entries) == 0 {
		return
	}

	if err := ingress.GenerateAll(entries, r.ingressDomain, r.ingressTLS); err != nil {
		log.Printf("Warning: ingress generation failed: %v", err)
		return
	}
	if err := ingress.ReloadCaddy(); err != nil {
		log.Printf("Warning: caddy reload failed: %v", err)
	}
}

// probeHealth performs a lightweight inline health check against a container.
// Returns true if the probe succeeds, false otherwise.
func probeHealth(svc types.Service, bridgeIP string) bool {
	if svc.HealthCheck == nil {
		return true
	}

	hc := svc.HealthCheck
	port := hc.Port
	if port == 0 && len(svc.Ports) > 0 {
		// Use the first container port if no explicit health-check port.
		port = svc.Ports[0].Container
	}
	if port == 0 {
		return true // nothing to probe
	}

	addr := bridgeIP
	if addr == "" {
		addr = "127.0.0.1"
	}
	target := net.JoinHostPort(addr, fmt.Sprintf("%d", port))

	switch {
	case hc.Type == "http" || hc.Type == "https":
		scheme := "http"
		if hc.Type == "https" {
			scheme = "https"
		}
		url := fmt.Sprintf("%s://%s%s", scheme, target, hc.Path)
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode >= 200 && resp.StatusCode < 400
	default:
		// TCP connect probe.
		conn, err := net.DialTimeout("tcp", target, 3*time.Second)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}
}

// topologicalSort uses Kahn's algorithm for topological sorting.
func topologicalSort(services []types.Service) []types.Service {
	if len(services) <= 1 {
		return services
	}

	inDegree := make(map[string]int)
	dependents := make(map[string][]string)
	nameIndex := make(map[string]int)

	for i, svc := range services {
		nameIndex[svc.Name] = i
		if _, ok := inDegree[svc.Name]; !ok {
			inDegree[svc.Name] = 0
		}
		for _, dep := range svc.DependsOn {
			inDegree[svc.Name]++
			dependents[dep] = append(dependents[dep], svc.Name)
		}
	}

	var queue []string
	for _, svc := range services {
		if inDegree[svc.Name] == 0 {
			queue = append(queue, svc.Name)
		}
	}

	var sorted []types.Service
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]

		if idx, ok := nameIndex[name]; ok {
			sorted = append(sorted, services[idx])
		}

		for _, dep := range dependents[name] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				queue = append(queue, dep)
			}
		}
	}

	if len(sorted) < len(services) {
		for _, svc := range services {
			found := false
			for _, s := range sorted {
				if s.Name == svc.Name {
					found = true
					break
				}
			}
			if !found {
				sorted = append(sorted, svc)
			}
		}
	}

	return sorted
}
