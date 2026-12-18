package core

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"goim/internal/domain"
)

const discoveryPort = domain.LANDiscoveryPort

func (n *Node) selectedInterface() *net.Interface {
	n.mu.Lock()
	name := n.data.State.Settings.Network
	n.mu.Unlock()
	if name == "" || name == "auto" {
		return nil
	}
	iface, _ := net.InterfaceByName(name)
	return iface
}
func (n *Node) selectedIPFor(endpoint string) (net.IP, error) {
	iface := n.selectedInterface()
	if iface == nil {
		if bound, ok := n.listener.Addr().(*net.TCPAddr); ok && !bound.IP.IsUnspecified() {
			return bound.IP, nil
		}
		return nil, nil
	}
	n.mu.Lock()
	routed := n.dnsEnabledLocked()
	n.mu.Unlock()
	var target netip.AddrPort
	if routed {
		target, _ = netip.ParseAddrPort(endpoint)
	}
	ipv6 := target.Addr().Unmap().Is6()
	addresses, _ := iface.Addrs()
	for _, a := range addresses {
		if v, ok := a.(*net.IPNet); ok && (v.IP.To4() == nil) == ipv6 {
			if !ipv6 {
				return v.IP.To4(), nil
			}
			if v.IP.IsLinkLocalUnicast() == target.Addr().IsLinkLocalUnicast() {
				return v.IP, nil
			}
		}
	}
	if routed {
		return nil, errors.New("所选网卡缺少与目标匹配的 IP 地址")
	}
	// Preserve the original LAN dialer's OS-selected source if the chosen interface has no IPv4.
	return nil, nil
}
func (n *Node) allowedRemote(remote net.Addr) bool {
	return n.allowedConnection(nil, remote)
}

// allowedConnection keeps traffic on the selected interface. A TCP connection
// qualifies when its local address belongs to that interface. Without a local
// address, a peer qualifies when it is on the interface's subnet or the system
// routes to it from one of the interface's addresses, so routed peers reached
// through the interface's gateway remain reachable.
func (n *Node) allowedConnection(local, remote net.Addr) bool {
	iface := n.selectedInterface()
	if iface == nil {
		return true
	}
	address, onInterface := remote, local != nil
	if onInterface {
		address = local
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	addresses, _ := iface.Addrs()
	for _, a := range addresses {
		if network, ok := a.(*net.IPNet); ok && (onInterface && network.IP.Equal(ip) || !onInterface && network.Contains(ip)) {
			return true
		}
	}
	if onInterface || ip == nil {
		return false
	}
	source := n.routeSource(ip)
	for _, a := range addresses {
		if network, ok := a.(*net.IPNet); ok && source != nil && network.IP.Equal(source) {
			return true
		}
	}
	return false
}

// routeSource returns the local address the system would use to reach ip.
// Connecting a UDP socket selects a route without sending a packet. Results
// are cached briefly because compatibility services check every datagram.
func (n *Node) routeSource(ip net.IP) net.IP {
	key := ip.String()
	now := time.Now()
	n.mu.Lock()
	cached, ok := n.routeSources[key]
	n.mu.Unlock()
	if ok && now.Before(cached.expires) {
		return cached.source
	}
	var source net.IP
	if probe, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: ip, Port: discoveryPort}); err == nil {
		source = probe.LocalAddr().(*net.UDPAddr).IP
		probe.Close()
	}
	n.mu.Lock()
	if n.routeSources == nil || len(n.routeSources) >= 256 {
		n.routeSources = make(map[string]routeSource)
	}
	n.routeSources[key] = routeSource{source: source, expires: now.Add(10 * time.Second)}
	n.mu.Unlock()
	return source
}

type routeSource struct {
	source  net.IP
	expires time.Time
}

func (n *Node) readDiscovery(c *net.UDPConn) {
	buf := make([]byte, 8192)
	for {
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		size, remote, err := c.ReadFromUDP(buf)
		if err != nil {
			if n.ctx.Err() != nil {
				return
			}
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				continue
			}
			return
		}
		n.handleDiscoveryMessage(buf[:size], remote.IP)
	}
}

func (n *Node) handleDiscoveryMessage(body []byte, remote net.IP) {
	var announcement announcement
	if json.Unmarshal(body, &announcement) != nil || announcement.Version != protocolVersion ||
		announcement.Peer.ID == keyID(n.key.Public().(ed25519.PublicKey)) || len(announcement.Peer.PublicKey) != ed25519.PublicKeySize ||
		announcement.Peer.ID != keyID(announcement.Peer.PublicKey) {
		return
	}
	signature := announcement.Signature
	announcement.Signature = nil
	raw, _ := json.Marshal(announcement)
	if !ed25519.Verify(announcement.Peer.PublicKey, raw, signature) {
		return
	}
	_, port, err := net.SplitHostPort(announcement.Peer.Address)
	if err != nil || port == "" {
		return
	}
	address := net.JoinHostPort(remote.String(), port)
	n.mu.Lock()
	connection := n.connections[announcement.Peer.ID]
	connected := connection != nil && (connection.peer.Address == address || time.Since(time.Unix(0, connection.lastRead.Load())) < 12*time.Second)
	invisible := n.data.State.Self.Presence == domain.PresenceInvisible
	n.mu.Unlock()
	if !connected && !invisible {
		n.dialTo(address, announcement.Peer.ID, true)
	}
}
func (n *Node) discoveryLoop() {
	defer n.wg.Done()
	address := &net.UDPAddr{IP: net.ParseIP(domain.LANDiscoveryGroup).To4(), Port: discoveryPort}
	var connections []*net.UDPConn
	networkName := "__initial__"
	previousNetwork := ""
	defer func() {
		for _, connection := range connections {
			connection.Close()
		}
	}()
	refresh := func(enabled bool, name string) {
		if !enabled {
			name = "\x00"
		}
		if name == networkName {
			return
		}
		networkName = name
		for _, connection := range connections {
			connection.Close()
		}
		connections = nil
		if !enabled {
			return
		}
		for _, iface := range n.discoveryInterfaces() {
			c, err := net.ListenMulticastUDP("udp4", &iface, address)
			if err != nil {
				continue
			}
			connections = append(connections, c)
			_ = c.SetReadBuffer(64 << 10)
			n.async(func() { n.readDiscovery(c) })
		}
		if len(connections) == 0 {
			networkName = "__initial__"
		}
	}
	announce := func(force bool) {
		s := n.snapshot(false)
		enabled := n.discovery && !s.Settings.DisableAutoDiscovery && s.Self.Presence != domain.PresenceInvisible
		network := s.Settings.Network + "|" + networkFingerprint(n.discoveryInterfaces())
		if previousNetwork != "" && previousNetwork != network {
			n.refreshNetworkConnections()
		}
		previousNetwork = network
		refresh(enabled, network)
		n.tickDNSDiscovery(network, force)
		if service := n.localSend.Load(); service != nil {
			service.UpdateProfile(s.Settings.Nickname, s.Settings.Network)
		}
		if enabled {
			p := s.Self
			p.Avatar = ""
			// Keep the signed announcement compatible with previous clients.
			p.Signature, p.Presence = "", ""
			p.Details, p.Version = domain.ProfileDetails{}, ""
			p.Address = n.advertisedAddress()
			p.RecallSupported = false
			p.PrintSupported = false
			p.RelaySupported = false
			a := announcement{Version: protocolVersion, Peer: p}
			raw, _ := json.Marshal(a)
			a.Signature = ed25519.Sign(n.key, raw)
			raw, _ = json.Marshal(a)
			for _, iface := range n.discoveryInterfaces() {
				addresses, _ := iface.Addrs()
				for _, local := range addresses {
					if network, ok := local.(*net.IPNet); ok && network.IP.To4() != nil {
						if c, err := net.DialUDP("udp4", &net.UDPAddr{IP: network.IP}, address); err == nil {
							_, _ = c.Write(raw)
							c.Close()
						}
					}
				}
			}
		}
		n.mu.Lock()
		var ids []string
		for id := range n.connections {
			ids = append(ids, id)
		}
		n.mu.Unlock()
		for _, id := range ids {
			_ = n.send(id, envelope{Type: "ping"})
			n.replay(id)
		}
		n.exchangePeerRoutes()
		n.mu.Lock()
		queued := make(map[string]bool)
		for _, delivery := range n.data.Outbox {
			transport, _, online := n.pendingRouteLocked(delivery)
			if transport == domain.TransportGoIM && n.connections[delivery.PeerID] == nil || transport != domain.TransportGoIM && online {
				queued[delivery.PeerID] = true
			}
		}
		n.mu.Unlock()
		for id := range queued {
			n.flushPeer(id, true)
		}
		for _, p := range s.Peers {
			if p.Transport == domain.TransportGoIM && !p.Online && p.Address != "" {
				n.dialTo(p.Address, p.ID, true)
			}
		}
		if (n.discovery && !s.Settings.DisableAutoDiscovery) || force {
			n.probePersistedCompatibility(force)
		}
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	announce(false)
	// Multicast replies arrive asynchronously. Only a user-initiated round opens a response window.
	var responses <-chan time.Time
	var refreshDeadline time.Time
	for {
		select {
		case <-ticker.C:
			n.expireWebUploads(time.Now())
			n.scheduleShareCheck()
			announce(false)
		case <-n.manualDiscovery:
			networkName = "__initial__"
			announce(true)
			refreshDeadline = time.Now().Add(8 * time.Second)
			responses = time.After(2 * time.Second)
		case <-responses:
			responses = nil
			n.mu.Lock()
			// Known peers and DNS lookups can take longer than the multicast response window.
			if (len(n.dialing) > 0 || n.dnsDirectory != nil && n.dnsDirectory.lookingUp) && time.Now().Before(refreshDeadline) {
				n.mu.Unlock()
				responses = time.After(250 * time.Millisecond)
				continue
			}
			n.contactRefresh.Pending = false
			n.contactRefresh.Sequence++
			n.mu.Unlock()
			n.signal()
		case <-n.discoveryWake:
			networkName = "__initial__"
			announce(true)
		case <-n.ctx.Done():
			return
		}
	}
}

func (n *Node) discoveryInterfaces() []net.Interface {
	if selected := n.selectedInterface(); selected != nil {
		return []net.Interface{*selected}
	}
	interfaces, _ := net.Interfaces()
	var usable []net.Interface
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok && network.IP.To4() != nil {
				usable = append(usable, iface)
				break
			}
		}
	}
	return usable
}

func networkFingerprint(interfaces []net.Interface) string {
	var parts []string
	for _, iface := range interfaces {
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok && network.IP.To4() != nil {
				parts = append(parts, iface.Name+":"+address.String())
			}
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

func (n *Node) refreshNetworkConnections() {
	valid := make(map[string]bool)
	for _, iface := range n.discoveryInterfaces() {
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok {
				valid[network.IP.String()] = true
			}
		}
	}
	n.mu.Lock()
	var connections []*peerConn
	for _, connection := range n.connections {
		connections = append(connections, connection)
	}
	network := n.data.State.Settings.Network
	n.mu.Unlock()
	for _, connection := range connections {
		if local, ok := connection.conn.LocalAddr().(*net.TCPAddr); ok && !local.IP.IsLoopback() && !valid[local.IP.String()] {
			connection.conn.Close()
		}
	}
	if bound, ok := n.listener.Addr().(*net.TCPAddr); ok {
		ip := browserIP(bound, network).String()
		n.mu.Lock()
		changed := n.localIP != ip
		n.localIP = ip
		if changed {
			n.data.State.Revision++
		}
		n.mu.Unlock()
		if changed {
			n.signal()
		}
	}
}
