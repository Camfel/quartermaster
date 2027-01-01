// Package network — bridge.go
//
// BridgeManager implements NetManager.  It creates a Linux bridge (qm0) with
// NAT for non-host-networked containers, manages IPAM, port forwarding via
// iptables DNAT, and VPN egress via Linux policy routing.
package network

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coreos/go-iptables/iptables"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"

	"quartermaster/pkg/types"
)

const bridgeName = "qm0"
const bridgeSubnet = "10.42.0.0/24"
const bridgeGW = "10.42.0.1"
const vpnRouteTable = 100

// bridgeHostMin/Max bound the usable host addresses in the /24: .0 is the
// network, .1 the gateway, and .255 the broadcast address.
const bridgeHostMin = 2
const bridgeHostMax = 254

// ipsFile persists the service→IP mapping across daemon restarts.
const ipsFile = "/var/lib/quartermaster/bridge-ips.json" // routing table ID for VPN egress

// BridgeManager implements NetManager.
type BridgeManager struct {
	mu     sync.Mutex
	setup  bool
	ipt4   *iptables.IPTables
	brLink netlink.Link
	dns    *DNSForwarder

	// ips tracks service-name → bridge IP for LookupIP and DNAT cleanup.
	ips map[string]net.IP
}

// NewBridgeManager creates a BridgeManager with defaults.
func NewBridgeManager() (*BridgeManager, error) {
	ipt, err := iptables.New()
	if err != nil {
		return nil, fmt.Errorf("iptables: %w", err)
	}
	return &BridgeManager{
		ipt4: ipt,
		ips:  make(map[string]net.IP),
	}, nil
}

// ── Setup / Teardown ────────────────────────────────────────────────────

// Setup creates the qm0 bridge, assigns the gateway IP, enables forwarding,
// and adds a masquerade rule for outbound NAT.  Idempotent.
func (b *BridgeManager) Setup() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.setup {
		return nil
	}

	// ── 1. Create the bridge ──────────────────────────────────────
	la := netlink.NewLinkAttrs()
	la.Name = bridgeName
	br := netlink.Link(&netlink.Bridge{LinkAttrs: la})
	if err := netlink.LinkAdd(br); err != nil {
		if !bridgeExists() {
			return fmt.Errorf("create bridge %s: %w", bridgeName, err)
		}
		log.Printf("Bridge %s already exists, reusing", bridgeName)
		br, err = netlink.LinkByName(bridgeName)
		if err != nil {
			return fmt.Errorf("look up existing bridge %s: %w", bridgeName, err)
		}
	}

	// ── 2. Assign gateway IP ──────────────────────────────────────
	gwAddr, _ := netlink.ParseAddr(bridgeGW + "/24")
	if err := netlink.AddrAdd(br, gwAddr); err != nil {
		if !addrExistsOnLink(bridgeName, bridgeGW) {
			return fmt.Errorf("assign IP to %s: %w", bridgeName, err)
		}
	}

	// ── 3. Bring up the bridge ────────────────────────────────────
	if err := netlink.LinkSetUp(br); err != nil {
		return fmt.Errorf("bring %s up: %w", bridgeName, err)
	}

	// ── 4. Enable IP forwarding ───────────────────────────────────
	os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644)

	// ── 5. iptables masquerade for outbound NAT ───────────────────
	if b.ipt4 != nil {
		exists, _ := b.ipt4.Exists("nat", "POSTROUTING", "-s", bridgeSubnet, "!", "-o", bridgeName, "-j", "MASQUERADE")
		if !exists {
			if err := b.ipt4.Append("nat", "POSTROUTING", "-s", bridgeSubnet, "!", "-o", bridgeName, "-j", "MASQUERADE"); err != nil {
				return fmt.Errorf("iptables masquerade rule: %w", err)
			}
		}
	}

	// ── 6. Start DNS forwarder on the bridge gateway ─────────────
	b.dns = NewDNSForwarder(b.LookupIP)
	if err := b.dns.Start(); err != nil {
		log.Printf("Warning: DNS forwarder failed to start: %v", err)
		b.dns = nil
	}

	b.setup = true
	b.brLink = br
	log.Printf("Bridge %s ready (subnet %s, gw %s, DNS on :53)", bridgeName, bridgeSubnet, bridgeGW)
	return nil
}

// Teardown removes the bridge and the masquerade rule.
func (b *BridgeManager) Teardown() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.setup {
		return nil
	}

	// ── Stop DNS forwarder ──────────────────────────────────────
	if b.dns != nil {
		b.dns.Stop()
		b.dns = nil
	}

	if b.ipt4 != nil {
		b.ipt4.Delete("nat", "POSTROUTING", "-s", bridgeSubnet, "!", "-o", bridgeName, "-j", "MASQUERADE")
	}

	br, err := netlink.LinkByName(bridgeName)
	if err == nil {
		netlink.LinkSetDown(br)
		netlink.LinkDel(br)
	}

	b.setup = false
	b.ips = make(map[string]net.IP)
	os.Remove(ipsFile)
	log.Printf("Bridge %s removed", bridgeName)
	return nil
}

// ── Attach / Detach ─────────────────────────────────────────────────────

// Attach implements NetManager.  For public (host-networked) services it
// returns an empty NetInfo.  For internal and vpn services it creates a
// network namespace, wires it to the bridge, assigns an IP, and configures
// DNS.  For vpn services with a gateway, it adds policy routing.
func (b *BridgeManager) Attach(serviceName string, profile string, vpnGateway string) (NetInfo, error) {
	p := NormaliseProfile(profile)
	if p == ProfilePublic {
		return NetInfo{}, nil
	}

	// ── Allocate IP ───────────────────────────────────────────────
	b.mu.Lock()
	ip, err := b.allocateIPLocked(serviceName)
	if err == nil {
		b.saveIPs()
	}
	b.mu.Unlock()
	if err != nil {
		return NetInfo{}, fmt.Errorf("allocate bridge IP for %s: %w", serviceName, err)
	}

	ipStr := ip.String()
	short := ShortName(serviceName)
	nsName := "qm-" + short
	hostVeth := "veth-h-" + short
	ctrVeth := "veth-c-" + short
	nsPath := filepath.Join("/var/run/netns", nsName)

	// ── 0. Clean up any stale namespace ───────────────────────────
	netns.DeleteNamed(nsName)
	syscall.Unmount(nsPath, syscall.MNT_DETACH)
	os.Remove(nsPath)

	// netns.NewNamed switches the calling OS thread into the new namespace,
	// so pin the goroutine to a single thread and restore the host namespace
	// before releasing it.  Without LockOSThread the scheduler can migrate
	// the goroutine and leak namespace state (AGENTS.md rule #1).
	runtime.LockOSThread()
	origNs, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("read host netns: %w", err)
	}

	// ── 1. Create a new network namespace ─────────────────────────
	nsFd, err := netns.NewNamed(nsName)
	if err != nil {
		netns.Set(origNs)
		origNs.Close()
		runtime.UnlockOSThread()
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("create netns %s: %w", nsName, err)
	}
	nsFd.Close()

	// Restore the host namespace and release the pinned thread.
	if err := netns.Set(origNs); err != nil {
		origNs.Close()
		runtime.UnlockOSThread()
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("restore host netns: %w", err)
	}
	origNs.Close()
	runtime.UnlockOSThread()

	// ── 2. Clean up stale veth pair from previous run ─────────────
	if hostLink, _ := netlink.LinkByName(hostVeth); hostLink != nil {
		netlink.LinkDel(hostLink)
	}

	// ── 3. Create veth pair ───────────────────────────────────────
	if b.brLink == nil {
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("bridge %s not initialised", bridgeName)
	}
	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: hostVeth},
		PeerName:  ctrVeth,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("create veth pair %s/%s: %w", hostVeth, ctrVeth, err)
	}

	// ── 4. Attach host end to the bridge ──────────────────────────
	hostLink, err := netlink.LinkByName(hostVeth)
	if err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("find %s: %w", hostVeth, err)
	}
	if err := netlink.LinkSetMaster(hostLink, b.brLink); err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("attach %s to bridge: %w", hostVeth, err)
	}
	if err := netlink.LinkSetUp(hostLink); err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("bring %s up: %w", hostVeth, err)
	}

	// ── 5. Move container end into the named namespace ────────────
	ctrLink, err := netlink.LinkByName(ctrVeth)
	if err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("find %s: %w", ctrVeth, err)
	}
	targetNs, err := netns.GetFromName(nsName)
	if err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("open netns %s: %w", nsName, err)
	}
	if err := netlink.LinkSetNsFd(ctrLink, int(targetNs)); err != nil {
		targetNs.Close()
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("move %s to netns %s: %w", ctrVeth, nsName, err)
	}
	targetNs.Close()

	// ── 6. Configure namespace: IP, routes, loopback ──────────────
	if err := b.configureNamespace(nsName, ctrVeth, ipStr); err != nil {
		b.cleanupNamespace(nsName, hostVeth)
		b.releaseIP(serviceName)
		return NetInfo{}, fmt.Errorf("configure netns %s: %w", nsName, err)
	}

	// ── 7. VPN policy routing (fail closed) ───────────────────────
	// A VPN-routed container must not start with unprotected egress, so if
	// the policy route cannot be installed, tear the namespace down and
	// surface the error instead of silently logging a warning.
	if p == ProfileVPN && vpnGateway != "" {
		gwIP := b.LookupIP(vpnGateway)
		if gwIP == nil {
			b.cleanupNamespace(nsName, hostVeth)
			b.releaseIP(serviceName)
			return NetInfo{}, fmt.Errorf("VPN gateway %q has no bridge IP; refusing unprotected egress for %s", vpnGateway, serviceName)
		}
		if err := b.setupVPNRouting(nsName, ipStr, gwIP.String(), ctrVeth); err != nil {
			b.cleanupNamespace(nsName, hostVeth)
			b.releaseIP(serviceName)
			return NetInfo{}, fmt.Errorf("VPN policy routing for %s: %w", serviceName, err)
		}
	}

	log.Printf("Attached netns %s for %s (IP: %s, path: %s)", nsName, serviceName, ipStr, nsPath)
	return NetInfo{NSPath: nsPath, IP: ip}, nil
}

// releaseIP removes a service's bridge IP from the map and persists the change.
func (b *BridgeManager) releaseIP(serviceName string) {
	b.mu.Lock()
	delete(b.ips, serviceName)
	b.saveIPs()
	b.mu.Unlock()
}

// allocateIPLocked assigns the lowest free bridge IP to serviceName.  It scans
// the allocation map instead of using a monotonic counter, so it can never
// wrap onto the gateway/network/broadcast address or reuse a live one, and it
// reports exhaustion rather than silently overwriting an address.
//
// The caller must hold b.mu; persistence is the caller's responsibility.
func (b *BridgeManager) allocateIPLocked(serviceName string) (net.IP, error) {
	used := make(map[byte]bool, len(b.ips))
	for _, ip := range b.ips {
		if ip4 := ip.To4(); ip4 != nil {
			used[ip4[3]] = true
		}
	}
	for last := bridgeHostMin; last <= bridgeHostMax; last++ {
		if used[byte(last)] {
			continue
		}
		ip := net.ParseIP(fmt.Sprintf("10.42.0.%d", last))
		b.ips[serviceName] = ip
		return ip, nil
	}
	return nil, fmt.Errorf("bridge subnet %s is exhausted (%d hosts in use)", bridgeSubnet, bridgeHostMax-bridgeHostMin+1)
}

// Detach implements NetManager.  Removes the namespace, veth pair, DNAT
// rules, VPN policy routes, and releases the IP.
// Always attempts cleanup regardless of profile — checks for resources
// defensively so stale state is cleaned even after daemon restarts.
func (b *BridgeManager) Detach(serviceName string, profile string) error {

	short := ShortName(serviceName)
	nsName := "qm-" + short
	hostVeth := "veth-h-" + short
	nsPath := filepath.Join("/var/run/netns", nsName)

	// ── Remove VPN policy routing ─────────────────────────────────
	b.mu.Lock()
	ip := b.ips[serviceName]
	delete(b.ips, serviceName)
	b.saveIPs()
	b.mu.Unlock()
	if ip != nil {
		b.teardownVPNRouting(nsName, ip.String())
	}

	// ── Remove DNAT rules ─────────────────────────────────────────
	b.removePorts(serviceName, ip)

	// ── Tear down veth + netns ────────────────────────────────────
	netlink.LinkDel(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: hostVeth}})
	netns.DeleteNamed(nsName)
	syscall.Unmount(nsPath, syscall.MNT_DETACH)
	os.Remove(nsPath)
	os.RemoveAll(fmt.Sprintf("/etc/netns/%s", nsName))

	log.Printf("Detached netns %s for %s", nsName, serviceName)
	return nil
}

// LookupIP implements NetManager.  Falls back to short-name lookup so
// IPs recovered from netns scanning (which only has short names) can be
// matched to full service names.
func (b *BridgeManager) LookupIP(serviceName string) net.IP {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ip := b.ips[serviceName]; ip != nil {
		return ip
	}
	return b.ips[ShortName(serviceName)]
}

// IPCount returns the number of bridge IPs currently allocated.
// Bridge IPs are /24 (254 usable), minus the gateway (.1) = 253 allocatable.
func (b *BridgeManager) IPCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.ips)
}

// IPFree returns the number of bridge IPs still available.
func (b *BridgeManager) IPFree() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	const maxUsable = 253
	free := maxUsable - len(b.ips)
	if free < 0 {
		return 0
	}
	return free
}

// ── DNS delgation ──────────────────────────────────────────────────────

// StartDNS implements NetManager.
func (b *BridgeManager) StartDNS() error {
	if b.dns == nil {
		b.dns = NewDNSForwarder(b.LookupIP)
	}
	return b.dns.Start()
}

// StopDNS implements NetManager.
func (b *BridgeManager) StopDNS() error {
	if b.dns == nil {
		return nil
	}
	return b.dns.Stop()
}

// UpdateDNSGateway implements NetManager.
func (b *BridgeManager) UpdateDNSGateway(gatewayName string, newIP net.IP) {
	if b.dns != nil {
		b.dns.UpdateGluetunIP(newIP)
	}
}

// Recover reads the persisted IP map from disk, falling back to scanning
// existing named network namespaces if the file doesn't exist (upgrade from
// older daemon versions that didn't persist the mapping).
// Must be called after Setup.
func (b *BridgeManager) Recover() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	data, err := os.ReadFile(ipsFile)
	if err == nil {
		var saved map[string]string
		if err := json.Unmarshal(data, &saved); err != nil {
			return fmt.Errorf("parse %s: %w", ipsFile, err)
		}
		for name, ipStr := range saved {
			ip := net.ParseIP(ipStr)
			if ip == nil {
				continue
			}
			b.ips[name] = ip
		}
		log.Printf("Recovered %d bridge IP(s) from %s", len(b.ips), ipsFile)

		// Re-apply fwmark VPN routing for existing containers after restart.
		if _, ok := b.ips["gluetun"]; ok {
			b.mu.Unlock()
			if err := b.RecoverVPNRouting("gluetun"); err != nil {
				log.Printf("Warning: recover VPN routing: %v", err)
			}
			b.mu.Lock()
		}

		// Clean stale DNAT rules pointing to IPs not in the current map.
		// Prevents accumulation of dead rules across daemon restarts.
		b.cleanStaleDNAT()

		return nil
	}

	// No persisted file — scan existing netns (upgrade path).
	return b.scanNetns()
}

// cleanStaleDNAT removes DNAT rules that point to bridge IPs not in the
// current IP map.  Prevents dead rules from accumulating after container
// recreates or IP changes.
func (b *BridgeManager) cleanStaleDNAT() {
	if b.ipt4 == nil {
		return
	}
	validIPs := make(map[string]bool)
	for _, ip := range b.ips {
		validIPs[ip.String()] = true
	}
	for _, chain := range []string{"PREROUTING", "OUTPUT"} {
		rules, err := b.ipt4.List("nat", chain)
		if err != nil {
			continue
		}
		for _, rule := range rules {
			if !strings.Contains(rule, "--to-destination") || !strings.Contains(rule, "10.42.0.") {
				continue
			}
			idx := strings.Index(rule, "--to-destination")
			if idx < 0 {
				continue
			}
			rest := strings.Fields(rule[idx:])
			if len(rest) < 2 {
				continue
			}
			dest := rest[1]
			if colon := strings.LastIndex(dest, ":"); colon > 0 {
				dest = dest[:colon]
			}
			if !validIPs[dest] {
				// Parse port and protocol from the iptables list output.
				// Format: "-A CHAIN -p tcp -m tcp --dport 9696 -j DNAT --to-destination 10.42.0.97:9696"
				proto := "tcp"
				if strings.Contains(rule, "-p udp") {
					proto = "udp"
				}
				dport := ""
				if dpIdx := strings.Index(rule, "--dport "); dpIdx >= 0 {
					dport = strings.Fields(rule[dpIdx:])[1]
				}
				if dport != "" {
					args := []string{"-p", proto, "--dport", dport, "-j", "DNAT", "--to-destination", rest[1]}
					if err := b.ipt4.Delete("nat", chain, args...); err != nil {
						log.Printf("Warning: cleanStaleDNAT %s: %v", chain, err)
					} else {
						log.Printf("Cleaned stale DNAT %s rule: %s (IP not in bridge map)", chain, dest)
					}
				}
			}
		}
	}
}

// RecoverVPNRouting re-applies the fwmark-based VPN routing for all
// existing containers after a daemon restart.  This ensures the mangle
// mark rules and host-level fwmark infrastructure are present even for
// containers that were created before the Network v2 upgrade.
func (b *BridgeManager) RecoverVPNRouting(vpnGateway string) error {
	log.Printf("RecoverVPNRouting: starting for gateway %s", vpnGateway)
	b.mu.Lock()
	gwIP := b.ips[vpnGateway]
	if gwIP == nil {
		gwIP = b.ips[ShortName(vpnGateway)]
	}
	b.mu.Unlock()

	if gwIP == nil {
		return fmt.Errorf("VPN gateway %s not found in IP map", vpnGateway)
	}

	// Ensure host-level fwmark routing infrastructure.
	if err := b.ensureFwmarkRouting(gwIP.String()); err != nil {
		return fmt.Errorf("ensure fwmark routing: %w", err)
	}

	// Re-apply mangle mark rule in every VPN container's namespace.
	b.mu.Lock()
	names := make([]string, 0, len(b.ips))
	for name := range b.ips {
		names = append(names, name)
	}
	b.mu.Unlock()

	for _, name := range names {
		nsName := "qm-" + ShortName(name)
		nsHandle, err := netns.GetFromName(nsName)
		if err != nil {
			continue
		}
		nsHandle.Close()

		runtime.LockOSThread()
		origNs, _ := netns.Get()
		targetNs, err := netns.GetFromName(nsName)
		if err != nil {
			runtime.UnlockOSThread()
			continue
		}
		netns.Set(targetNs)

		ipt, err := iptables.New()
		if err != nil {
			netns.Set(origNs)
			origNs.Close()
			targetNs.Close()
			runtime.UnlockOSThread()
			continue
		}

		// Rule 1: RETURN for established connections so response
		// packets to the host/laptop aren't routed through the VPN.
		ctArgs := []string{"-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "RETURN"}
		if exists, _ := ipt.Exists("mangle", "OUTPUT", ctArgs...); !exists {
			ipt.Insert("mangle", "OUTPUT", 1, ctArgs...)
		}

		// Rule 2: mark new outbound connections for VPN routing.
		mangleArgs := []string{"!", "-d", bridgeSubnet, "-j", "MARK", "--set-mark", "100"}
		if exists, _ := ipt.Exists("mangle", "OUTPUT", mangleArgs...); !exists {
			if err := ipt.Insert("mangle", "OUTPUT", 2, mangleArgs...); err != nil {
				log.Printf("Warning: mangle insert for %s: %v", name, err)
			} else {
				log.Printf("Recovered VPN mangle rule for %s", name)
			}
		}
		netns.Set(origNs)
		origNs.Close()
		targetNs.Close()
		runtime.UnlockOSThread()
	}

	return nil
}

// scanNetns reads bridge IPs from existing named network namespaces.
// This is a fallback for upgrades from daemon versions that didn't
// persist the IP mapping.  The short name mapping means recovered
// names are the first 8 characters of the service name.
func (b *BridgeManager) scanNetns() error {
	entries, err := os.ReadDir("/var/run/netns")
	if err != nil {
		return nil // no netns directory, nothing to recover
	}

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "qm-") {
			continue
		}
		short := strings.TrimPrefix(name, "qm-")
		ctrVeth := "veth-c-" + short

		handle, err := getHandle(name)
		if err != nil {
			continue
		}

		link, err := handle.LinkByName(ctrVeth)
		if err != nil {
			handle.Delete()
			continue
		}
		addrs, err := handle.AddrList(link, netlink.FAMILY_V4)
		handle.Delete()

		if err != nil || len(addrs) == 0 {
			continue
		}

		ip := addrs[0].IP
		b.ips[short] = ip
		log.Printf("Recovered bridge IP: %s → %s", short, ip)
	}

	b.saveIPs() // persist for next restart
	log.Printf("Scanned netns: recovered %d bridge IP(s)", len(b.ips))
	return nil
}

// saveIPs persists the current IP map to disk.
func (b *BridgeManager) saveIPs() {
	saved := make(map[string]string, len(b.ips))
	for name, ip := range b.ips {
		saved[name] = ip.String()
	}
	data, err := json.Marshal(saved)
	if err != nil {
		log.Printf("Warning: failed to marshal bridge IPs: %v", err)
		return
	}
	os.MkdirAll(filepath.Dir(ipsFile), 0755)
	if err := os.WriteFile(ipsFile, data, 0644); err != nil {
		log.Printf("Warning: failed to persist bridge IPs: %v", err)
	}
}

// ConfigureVPNGateway enters the gateway's network namespace and configures
// it to accept and NAT forwarded traffic from the bridge subnet.  This is
// needed because VPN gateway containers (like Gluetun) typically have a
// restrictive FORWARD policy and no MASQUERADE rule for external traffic.
//
// The configuration runs asynchronously after a delay because gateway
// containers often reset their firewall during startup, which would wipe
// our rules if applied too early.
func (b *BridgeManager) ConfigureVPNGateway(serviceName string) error {
	go b.configureVPNGatewayAfterDelay(serviceName)
	return nil
}

func (b *BridgeManager) configureVPNGatewayAfterDelay(serviceName string) {
	// Gluetun can take 20-40s to fully initialise its firewall.
	// Retry at increasing intervals to win the race.
	for _, delay := range []time.Duration{10, 20, 30} {
		time.Sleep(delay * time.Second)
		if b.tryConfigureGateway(serviceName) {
			return
		}
	}
	log.Printf("Warning: failed to configure VPN gateway %s after retries", serviceName)
}

// tryConfigureGateway attempts the configuration and returns true if the
// rules were applied (verified by checking FORWARD chain).
func (b *BridgeManager) tryConfigureGateway(serviceName string) bool {
	nsName := "qm-" + ShortName(serviceName)

	nsHandle, err := netns.GetFromName(nsName)
	if err != nil {
		return false
	}
	defer nsHandle.Close()

	origNs, _ := netns.Get()
	defer origNs.Close()

	// Lock the OS thread so Go's scheduler doesn't leak the namespace
	// switch to other goroutines (AGENTS.md rule #1).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := netns.Set(nsHandle); err != nil {
		return false
	}
	defer netns.Set(origNs)

	ipt, err := iptables.New()
	if err != nil {
		return false
	}

	if err := ipt.Append("filter", "FORWARD", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"); err != nil {
		log.Printf("Warning: gateway FORWARD conntrack: %v", err)
	}
	if err := ipt.Append("filter", "FORWARD", "-s", bridgeSubnet, "-j", "ACCEPT"); err != nil {
		log.Printf("Warning: gateway FORWARD accept for %s: %v", bridgeSubnet, err)
	}

	exists, _ := ipt.Exists("nat", "POSTROUTING", "-s", bridgeSubnet, "-j", "MASQUERADE")
	if !exists {
		if err := ipt.Append("nat", "POSTROUTING", "-s", bridgeSubnet, "-j", "MASQUERADE"); err != nil {
			log.Printf("Warning: gateway MASQUERADE for %s: %v", bridgeSubnet, err)
		}
	}

	os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644)

	// Add TCP MSS clamping to prevent fragmentation on the VPN tunnel.
	// VPN tunnels have reduced MTU; without MSS clamping, TCP connections
	// can stall because large packets get fragmented or dropped.
	ipt.Append("filter", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--set-mss", "1350")

	// Verify the rules actually took effect (gluetun may reset firewall).
	rules, _ := ipt.List("filter", "FORWARD")
	hasRule := false
	for _, r := range rules {
		if strings.Contains(r, bridgeSubnet) && strings.Contains(r, "ACCEPT") {
			hasRule = true
			break
		}
	}
	if !hasRule {
		return false
	}

	log.Printf("Configured VPN gateway %s to forward bridge subnet %s", serviceName, bridgeSubnet)
	return true
}

// ── Port forwarding ─────────────────────────────────────────────────────

// ExposePorts adds iptables DNAT rules so host ports forward to the
// container's bridge IP.  The rules are tracked by container name for
// cleanup on Detach.
func (b *BridgeManager) ExposePorts(containerName string, containerIP net.IP, ports []types.Port) {
	if containerIP == nil || b.ipt4 == nil {
		return
	}
	ipStr := containerIP.String()
	for _, p := range ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		dport := fmt.Sprintf("%d", p.Host)
		to := fmt.Sprintf("%s:%d", ipStr, p.Container)

		// Clean any stale DNAT rules for this port that point to a
		// different IP.  Prevents accumulation of dead rules when a
		// container's bridge IP changes across recreates.
		for _, chain := range []string{"PREROUTING", "OUTPUT"} {
			rules, _ := b.ipt4.List("nat", chain)
			for _, rule := range rules {
				rdport, ok := ruleField(rule, "--dport")
				if !ok || rdport != dport {
					continue
				}
				destIP, ok := ruleDestIP(rule)
				if !ok || destIP == ipStr {
					continue
				}
				if args := ruleToDeleteArgs(rule, ipStr); args != nil {
					b.ipt4.Delete("nat", chain, args...)
					log.Printf("Cleaned stale DNAT %s rule for port %s (was pointing to %s)", chain, dport, destIP)
				}
			}
		}

		args := []string{"-p", proto, "--dport", dport, "-j", "DNAT", "--to-destination", to}
		exists, _ := b.ipt4.Exists("nat", "PREROUTING", args...)
		if exists {
			continue
		}
		if err := b.ipt4.Append("nat", "PREROUTING", args...); err != nil {
			log.Printf("Warning: DNAT %s:%d → %s: %v", containerName, p.Host, to, err)
		} else {
			log.Printf("Exposed %s port %d/%s → %s (PREROUTING)", containerName, p.Host, proto, to)
		}

		// Also add OUTPUT chain DNAT so host-local traffic works
		// (e.g. curl localhost:8080) — rule #39.
		argsOut := []string{"-p", proto, "--dport", dport, "-j", "DNAT", "--to-destination", to}
		existsOut, _ := b.ipt4.Exists("nat", "OUTPUT", argsOut...)
		if !existsOut {
			if err := b.ipt4.Append("nat", "OUTPUT", argsOut...); err != nil {
				log.Printf("Warning: DNAT OUTPUT %s:%d → %s: %v", containerName, p.Host, to, err)
			} else {
				log.Printf("Exposed %s port %d/%s → %s (OUTPUT)", containerName, p.Host, proto, to)
			}
		}
	}
}

// removePorts deletes all DNAT rules for a container by matching its IP
// in both PREROUTING and OUTPUT chains.
func (b *BridgeManager) removePorts(containerName string, ip net.IP) {
	if ip == nil || b.ipt4 == nil {
		return
	}
	ipStr := ip.String()

	for _, chain := range []string{"PREROUTING", "OUTPUT"} {
		rules, err := b.ipt4.List("nat", chain)
		if err != nil {
			continue
		}
		for _, rule := range rules {
			destIP, ok := ruleDestIP(rule)
			if !ok || destIP != ipStr {
				continue
			}
			args := ruleToDeleteArgs(rule, ipStr)
			if args != nil {
				if err := b.ipt4.Delete("nat", chain, args...); err != nil {
					log.Printf("Warning: failed to delete DNAT %s rule for %s: %v", chain, containerName, err)
				} else {
					log.Printf("Removed DNAT %s rule for %s (%s)", chain, containerName, ipStr)
				}
			}
		}
	}
}

// ruleField returns the value following a flag in an iptables -S rule line
// (e.g. ruleField(rule, "--dport") returns "8080", true).
func ruleField(rule, flag string) (string, bool) {
	fields := strings.Fields(rule)
	for i, f := range fields {
		if f == flag && i+1 < len(fields) {
			return fields[i+1], true
		}
	}
	return "", false
}

// ruleDestIP extracts the IP from a DNAT rule's --to-destination value
// ("10.42.0.5", "10.42.0.5:80" or "10.42.0.5:80-90").  Matching on the exact
// IP avoids treating 10.42.0.5 as a prefix of 10.42.0.50.
func ruleDestIP(rule string) (string, bool) {
	dest, ok := ruleField(rule, "--to-destination")
	if !ok {
		return "", false
	}
	host := dest
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]"), true
}

// ruleToDeleteArgs converts an iptables rule line to deletion args.
// Input:  "-A PREROUTING -p tcp -m tcp --dport 8080 -j DNAT --to-destination 10.42.0.5:80"
// Output: ["-p", "tcp", "--dport", "8080", "-j", "DNAT", "--to-destination", "10.42.0.5:80"]
func ruleToDeleteArgs(rule, ipStr string) []string {
	rule = strings.TrimSpace(rule)
	parts := strings.Fields(rule)
	var args []string
	skipNext := false
	for _, p := range parts {
		if skipNext {
			skipNext = false
			continue
		}
		switch p {
		case "-A", "PREROUTING", "OUTPUT":
			continue
		case "-m":
			skipNext = true
			continue
		case "-p", "--dport", "-j", "--to-destination":
			args = append(args, p)
		default:
			args = append(args, p)
		}
	}
	if len(args) < 6 {
		return nil
	}
	return args
}

// ── VPN policy routing ──────────────────────────────────────────────────

// setupVPNRouting adds a connection-mark mangle rule inside the container's
// namespace so non-bridge, non-LAN egress is marked with fwmark 100.  The
// host's shared fwmark-based routing table 100 directs marked packets through
// the VPN gateway.  This replaces per-container ip rules with one shared
// routing table for the whole VPN zone.
func (b *BridgeManager) setupVPNRouting(nsName, containerIP, gatewayIP, ctrVeth string) error {
	gw := net.ParseIP(gatewayIP)
	if gw == nil {
		return fmt.Errorf("invalid gateway IP %q", gatewayIP)
	}

	handle, err := getHandle(nsName)
	if err != nil {
		return fmt.Errorf("open netns %s for VPN routing: %w", nsName, err)
	}
	defer handle.Delete()

	// Get the veth link index so routes resolve correctly.
	// Without LinkIndex the kernel may fail with "no such device"
	// when the gateway isn't directly attached to any interface.
	ctrLink, err := handle.LinkByName(ctrVeth)
	if err != nil {
		return fmt.Errorf("find %s in ns %s: %w", ctrVeth, nsName, err)
	}
	linkIndex := ctrLink.Attrs().Index

	// Source-based policy routing: traffic FROM this container's IP
	// uses table 100 which routes through the VPN gateway.  This is
	// more reliable than fwmark-based routing which can lose marks
	// across bridge forwarding on some kernels.

	// Direct routes: bridge, LAN, and Tailscale subnets bypass the VPN
	// so responses to the host and local network are not tunneled.
	_, bridgeNet, _ := net.ParseCIDR(bridgeSubnet)
	_, lanNet, _ := net.ParseCIDR("192.168.0.0/24")
	_, tailscaleNet, _ := net.ParseCIDR("100.64.0.0/10")

	for _, entry := range []struct {
		dst *net.IPNet
		gw  net.IP
	}{
		{bridgeNet, nil},                                              // bridge — direct L2
		{lanNet, net.ParseIP(bridgeGW)},                               // LAN — via bridge GW to host
		{tailscaleNet, net.ParseIP(bridgeGW)},                         // Tailscale — via bridge GW to host
		{&net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, gw}, // internet via VPN
	} {
		route := &netlink.Route{
			LinkIndex: linkIndex,
			Dst:       entry.dst,
			Gw:        entry.gw,
			Table:     vpnRouteTable,
		}
		if err := handle.RouteAdd(route); err != nil && !os.IsExist(err) {
			return fmt.Errorf("add route to table %d: %w", vpnRouteTable, err)
		}
	}

	src, _ := netlink.ParseIPNet(containerIP + "/32")
	rule := netlink.NewRule()
	rule.Table = vpnRouteTable
	rule.Src = src
	if err := handle.RuleAdd(rule); err != nil && !os.IsExist(err) {
		return fmt.Errorf("add ip rule from %s: %w", containerIP, err)
	}

	log.Printf("VPN routing: %s → table %d via %s", containerIP, vpnRouteTable, gatewayIP)
	return nil
}

// teardownVPNRouting removes the source-based policy routing rule from
// the container's namespace.
func (b *BridgeManager) teardownVPNRouting(nsName, containerIP string) {
	handle, err := getHandle(nsName)
	if err != nil {
		return // namespace already gone
	}
	defer handle.Delete()

	src, err := netlink.ParseIPNet(containerIP + "/32")
	if err != nil {
		return
	}
	rule := netlink.NewRule()
	rule.Table = vpnRouteTable
	rule.Src = src
	handle.RuleDel(rule)
	log.Printf("Removed VPN routing rule for %s", containerIP)
}

// ── Fwmark routing infrastructure (host-level) ─────────────────────────

// ensureFwmarkRouting sets up the shared fwmark-based routing on the host.
// A single ip rule (fwmark 100 → table 100) and a single default route
// via the VPN gateway replace the old per-container policy rules.
// Idempotent; safe to call multiple times.
func (b *BridgeManager) ensureFwmarkRouting(gatewayIP string) error {
	rule := netlink.NewRule()
	rule.Mark = 100
	rule.Table = vpnRouteTable
	if err := netlink.RuleAdd(rule); err != nil && !os.IsExist(err) {
		return fmt.Errorf("add fwmark 100 rule: %w", err)
	}

	gw := net.ParseIP(gatewayIP)
	if gw == nil {
		return fmt.Errorf("invalid gateway IP %q", gatewayIP)
	}
	route := &netlink.Route{
		Dst:   &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:    gw,
		Table: vpnRouteTable,
	}
	if err := netlink.RouteReplace(route); err != nil {
		return fmt.Errorf("add fwmark default route via %s: %w", gatewayIP, err)
	}
	log.Printf("Fwmark routing: table %d default via %s", vpnRouteTable, gatewayIP)
	return nil
}

// UpdateGatewayRoute implements NetManager.  Replaces the default route in
// table 100 when the VPN gateway's bridge IP changes.  No container
// recreates needed.
func (b *BridgeManager) UpdateGatewayRoute(gatewayIP string) error {
	gw := net.ParseIP(gatewayIP)
	if gw == nil {
		return fmt.Errorf("invalid gateway IP %q", gatewayIP)
	}
	route := &netlink.Route{
		Dst:   &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:    gw,
		Table: vpnRouteTable,
	}
	if err := netlink.RouteReplace(route); err != nil {
		return fmt.Errorf("replace fwmark route via %s: %w", gatewayIP, err)
	}
	log.Printf("Updated fwmark route: table %d default via %s", vpnRouteTable, gatewayIP)
	return nil
}

// UpdateVPNRoute implements NetManager.  Replaces the default route in a
// container netns's policy table (table 100) when the VPN gateway's bridge
// IP changes.  The host-side fwmark route is handled by UpdateGatewayRoute;
// this keeps the container's source-based egress pointing at the live
// gateway so traffic doesn't die with EHOSTUNREACH after a gluetun
// recreate.  The LinkIndex is required — without it the kernel can reject
// the route when the gateway isn't directly attached to the interface.
func (b *BridgeManager) UpdateVPNRoute(nsName, gatewayIP, ctrVeth string) error {
	gw := net.ParseIP(gatewayIP)
	if gw == nil {
		return fmt.Errorf("invalid gateway IP %q", gatewayIP)
	}

	handle, err := getHandle(nsName)
	if err != nil {
		return fmt.Errorf("open netns %s for VPN route update: %w", nsName, err)
	}
	defer handle.Delete()

	ctrLink, err := handle.LinkByName(ctrVeth)
	if err != nil {
		return fmt.Errorf("find %s in ns %s: %w", ctrVeth, nsName, err)
	}

	route := &netlink.Route{
		LinkIndex: ctrLink.Attrs().Index,
		Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:        gw,
		Table:     vpnRouteTable,
	}
	if err := handle.RouteReplace(route); err != nil {
		return fmt.Errorf("replace default route in table %d: %w", vpnRouteTable, err)
	}
	log.Printf("VPN routing: updated %s → table %d via %s", ctrVeth, vpnRouteTable, gatewayIP)
	return nil
}

// ── Namespace-scoped netlink helpers ────────────────────────────────────

// getHandle returns a netlink.Handle bound to a named network namespace.
// Using NewHandleAt is thread-safe and prevents namespace leakage to the
// host (unlike netns.Set which can leak due to goroutine scheduling).
func getHandle(nsName string) (*netlink.Handle, error) {
	nsHandle, err := netns.GetFromName(nsName)
	if err != nil {
		return nil, err
	}
	// NewHandleAt binds its netlink sockets to the namespace but does not
	// take ownership of the NsHandle fd, so close it on the way out.
	defer nsHandle.Close()

	handle, err := netlink.NewHandleAt(nsHandle)
	if err != nil {
		return nil, err
	}
	return handle, nil
}

func (b *BridgeManager) configureNamespace(nsName, ctrVeth, ip string) error {
	handle, err := getHandle(nsName)
	if err != nil {
		return fmt.Errorf("open netns %s: %w", nsName, err)
	}
	defer handle.Delete()

	ctrLink, err := handle.LinkByName(ctrVeth)
	if err != nil {
		return fmt.Errorf("find %s in ns: %w", ctrVeth, err)
	}

	addr, _ := netlink.ParseAddr(ip + "/24")
	if err := handle.AddrAdd(ctrLink, addr); err != nil {
		return fmt.Errorf("assign IP %s to %s: %w", ip, ctrVeth, err)
	}
	if err := handle.LinkSetUp(ctrLink); err != nil {
		return fmt.Errorf("bring %s up: %w", ctrVeth, err)
	}

	// ── Disable rp_filter on the container veth so return-path
	//    traffic from VPN gateway works correctly (rule #5).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	origNs, _ := netns.Get()
	defer origNs.Close()
	defer netns.Set(origNs)
	if targetNs, err := netns.GetFromName(nsName); err == nil {
		defer targetNs.Close()
		netns.Set(targetNs)
		rpPath := fmt.Sprintf("/proc/sys/net/ipv4/conf/%s/rp_filter", ctrVeth)
		os.WriteFile(rpPath, []byte("0"), 0644)
	}

	lo, _ := handle.LinkByName("lo")
	if lo != nil {
		handle.LinkSetUp(lo)
	}

	gw := net.ParseIP(bridgeGW)
	route := &netlink.Route{
		Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:  gw,
	}
	if err := handle.RouteAdd(route); err != nil && !os.IsExist(err) {
		return fmt.Errorf("add default route via %s: %w", bridgeGW, err)
	}

	return nil
}

func (b *BridgeManager) cleanupNamespace(nsName, hostVeth string) {
	netlink.LinkDel(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: hostVeth}})
	netns.DeleteNamed(nsName)
}

// ── Static helpers ──────────────────────────────────────────────────────

func bridgeExists() bool {
	_, err := netlink.LinkByName(bridgeName)
	return err == nil
}

func addrExistsOnLink(linkName, ip string) bool {
	link, err := netlink.LinkByName(linkName)
	if err != nil {
		return false
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if strings.HasPrefix(a.IPNet.String(), ip+"/") {
			return true
		}
	}
	return false
}

// ShortName truncates a name to 8 characters for interface and namespace
// naming.  Names longer than 8 characters can collide (e.g. "jellyfin-web"
// and "jellyfin-api"); ValidateShortNames rejects such configurations before
// any namespace is created.
func ShortName(name string) string {
	if name == "" {
		return "ctr"
	}
	n := len(name)
	if n > 8 {
		n = 8
	}
	return name[:n]
}
