package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/MahajanTarun/Remote-Setu/rendezvous"
)

func main() {
	addr := flag.String("listen", ":8080", "listen address")
	cert := flag.String("tls-cert", "", "TLS certificate file (enables HTTPS/WSS)")
	key := flag.String("tls-key", "", "TLS private key file")
	publicURL := flag.String("public-url", "", "public base URL used in relay links (e.g. https://relay.example.com)")
	adminToken := flag.String("admin-token", "",
		"token that unlocks the full peer listing (also read from RDPLINK_ADMIN_TOKEN)")
	tunnelDomain := flag.String("tunnel-domain", "",
		"serve each tunnelled host at <peer-id>.<domain> so hosts are isolated from each other "+
			"(needs wildcard DNS and a wildcard TLS certificate)")
	allowedPeers := flag.String("allowed-peers", "",
		"comma-separated peer IDs that may register and open a tunnel (default: any peer)")
	stateFile := flag.String("state-file", "",
		"file that keeps the peer key pins across restarts (also read from RDPLINK_STATE_FILE)")
	trustProxy := flag.Bool("trust-proxy", false,
		"take client addresses from X-Forwarded-For for connections from a reverse proxy on this machine")
	flag.Parse()
	token := *adminToken
	if token == "" {
		token = strings.TrimSpace(os.Getenv("RDPLINK_ADMIN_TOKEN"))
	}
	state := *stateFile
	if state == "" {
		state = strings.TrimSpace(os.Getenv("RDPLINK_STATE_FILE"))
	}
	var peers []string
	for _, id := range strings.Split(*allowedPeers, ",") {
		if id = strings.TrimSpace(id); id != "" {
			peers = append(peers, id)
		}
	}
	err := rendezvous.RunWith(rendezvous.Options{
		Addr: *addr, CertFile: *cert, KeyFile: *key, PublicURL: *publicURL,
		AdminToken: token, TunnelDomain: *tunnelDomain, AllowedPeers: peers, StateFile: state,
		TrustProxy: *trustProxy,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
