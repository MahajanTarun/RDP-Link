// Package mdns lets devices on one network find each other by Remote Setu ID, so
// a saved device keeps working when its address changes.
package mdns

import (
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/mdns"
)

// ServiceType is the name hosts are announced under.
const ServiceType = "_office-rdp._tcp"

// rescanEvery is how soon a cable plugged in later, or another Wi-Fi network,
// is noticed.
const rescanEvery = 15 * time.Second

var quiet = log.New(io.Discard, "", 0)

// link is one network connection of this machine with its IPv4 addresses.
type link struct {
	iface net.Interface
	ips   []net.IP
	nets  []*net.IPNet
}

// key changes whenever the announcement has to change.
func (l link) key() string {
	parts := []string{l.iface.Name}
	for _, ip := range l.ips {
		parts = append(parts, ip.String())
	}
	return strings.Join(parts, " ")
}

// links lists the connections other devices can reach: Wi-Fi, a network cable
// and a cable straight to the other computer all count.
func links() []link {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []link
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 ||
			ifc.Flags&net.FlagMulticast == 0 || ifc.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		l := link{iface: ifc}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				l.ips = append(l.ips, n.IP.To4())
				l.nets = append(l.nets, n)
			}
		}
		if len(l.ips) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// Advertise announces a host on every connection until done is closed, and
// follows changes of networks and addresses. It returns the number of
// connections it started with.
func Advertise(instance, host string, port int, txt []string, done <-chan struct{}) int {
	running := map[string]*mdns.Server{}
	refresh := func() {
		current := map[string]bool{}
		for _, l := range links() {
			key := l.key()
			current[key] = true
			if running[key] != nil {
				continue
			}
			// Each connection gets its own names. Linux delivers a question to
			// the sockets of every connection, so a machine with Docker or
			// virtual machines answers several times; under one name, the
			// asker would keep only the last address.
			tag := strconv.Itoa(l.iface.Index)
			service, err := mdns.NewMDNSService(instance+"-"+tag, ServiceType, "local.",
				strings.TrimSuffix(host, ".")+"-"+tag+".", port, l.ips, txt)
			if err != nil {
				continue
			}
			iface := l.iface
			server, err := mdns.NewServer(&mdns.Config{Zone: service, Iface: &iface, Logger: quiet})
			if err == nil {
				running[key] = server
			}
		}
		for key, server := range running {
			if !current[key] {
				_ = server.Shutdown()
				delete(running, key)
			}
		}
	}
	refresh()
	started := len(running)
	go func() {
		tick := time.NewTicker(rescanEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				for _, server := range running {
					_ = server.Shutdown()
				}
				return
			case <-tick.C:
				refresh()
			}
		}
	}()
	return started
}

// Found is a host that answered.
type Found struct {
	PeerID string `json:"peerId"`
	Addr   string `json:"addr"`
}

func digits(text string) string {
	return strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, text)
}

// reachable leaves out the addresses of a device that only exist inside it,
// such as Docker networks, when it also has one on a network of this machine.
func reachable(found []Found, nets []*net.IPNet) []Found {
	near := func(f Found) bool {
		host, _, _ := net.SplitHostPort(f.Addr)
		ip := net.ParseIP(host)
		for _, n := range nets {
			if ip != nil && n.Contains(ip) {
				return true
			}
		}
		return false
	}
	hasNear := map[string]bool{}
	for _, f := range found {
		if near(f) {
			hasNear[f.PeerID] = true
		}
	}
	out := []Found{}
	for _, f := range found {
		if !hasNear[f.PeerID] || near(f) {
			out = append(out, f)
		}
	}
	return out
}

// Find asks on every connection for hosts, or for one when peerID is given. It
// waits for the given time, or until that one host has answered. A busy device
// can take a second or two, and Wi-Fi drops such packets now and then, so the
// question is repeated after a third of the time.
func Find(peerID string, wait time.Duration) []Found {
	want := digits(peerID)
	all := links()
	var nets []*net.IPNet
	for _, l := range all {
		nets = append(nets, l.nets...)
	}
	answers := make(chan Found)
	done := make(chan struct{})
	defer close(done)
	ask := func(wait time.Duration) {
		for _, l := range all {
			go query(l.iface, wait, answers, done)
		}
	}
	ask(wait)
	again := time.After(wait / 3)
	finish := time.After(wait)
	out := []Found{}
	seen := map[Found]bool{}
	for {
		select {
		case f := <-answers:
			if seen[f] || (want != "" && f.PeerID != want) {
				continue
			}
			seen[f] = true
			out = append(out, f)
			if want != "" {
				// Its other addresses arrive at the same moment.
				finish = time.After(150 * time.Millisecond)
			}
		case <-again:
			ask(wait - wait/3)
		case <-finish:
			return reachable(out, nets)
		}
	}
}

// query passes on every host that answers on one connection.
func query(iface net.Interface, wait time.Duration, answers chan<- Found, done <-chan struct{}) {
	entries := make(chan *mdns.ServiceEntry, 32)
	go func() {
		_ = mdns.Query(&mdns.QueryParam{
			Service: ServiceType, Domain: "local", Timeout: wait,
			Interface: &iface, Entries: entries, DisableIPv6: true, Logger: quiet,
		})
		close(entries)
	}()
	for e := range entries {
		id := ""
		for _, field := range e.InfoFields {
			if v, ok := strings.CutPrefix(field, "peerId="); ok {
				id = digits(v)
			}
		}
		if e.AddrV4 == nil || id == "" {
			continue
		}
		select {
		case answers <- Found{id, net.JoinHostPort(e.AddrV4.String(), strconv.Itoa(e.Port))}:
		case <-done:
		}
	}
}
