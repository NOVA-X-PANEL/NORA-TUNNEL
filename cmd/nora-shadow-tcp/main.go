// Command nora-shadow-tcp runs a single TCP mapping under a service supervisor.
// Each host needs a dedicated OpenSSH private key and the other host's public key.
package main

import (
	"flag"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/shadow"
	"golang.org/x/crypto/ssh"
	"log"
	"net"
	"os"
)

func main() {
	listen := flag.String("listen", "", "TCP listen address")
	remote := flag.String("connect", "", "Shadow server address (client only)")
	port := flag.Int("target", 0, "allowed loopback TCP destination")
	keyFile := flag.String("key", "identity", "local private key")
	peerFile := flag.String("peer", "peer.pub", "pinned peer public key")
	flag.Parse()
	if *port < 1 || *port > 65535 || *listen == "" {
		log.Fatal("listen and target required")
	}
	b, err := os.ReadFile(*keyFile)
	if err != nil {
		log.Fatal(err)
	}
	key, err := ssh.ParsePrivateKey(b)
	if err != nil {
		log.Fatal(err)
	}
	b, err = os.ReadFile(*peerFile)
	if err != nil {
		log.Fatal(err)
	}
	peer, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		log.Fatal(err)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	if *remote == "" {
		log.Fatal(shadow.ServeScoped(l, uint16(*port), key, peer))
	}
	log.Fatal(shadow.ForwardScoped(l, *remote, uint16(*port), key, peer))
}
