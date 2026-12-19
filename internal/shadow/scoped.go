package shadow

import (
	"bytes"
	"errors"
	"net"
	"time"

	"golang.org/x/crypto/ssh"
)

// ServeScoped uses the existing Shadow data plane without firewall or dashboard access.
func ServeScoped(l net.Listener, port uint16, key ssh.Signer, peer ssh.PublicKey) error {
	if port == 0 || key == nil || peer == nil {
		return errors.New("port and both identities required")
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() != "nora-shadow" || !bytes.Equal(peer.Marshal(), k.Marshal()) {
			return nil, errors.New("unrecognized peer")
		}
		return nil, nil
	}}
	cfg.AddHostKey(key)
	s := &Server{tcpOnlyPort: port, listener: l, closing: make(chan struct{})}
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handleConn(c, cfg)
	}
}

// ForwardScoped returns on transport failure so the service supervisor can reconnect.
func ForwardScoped(l net.Listener, addr string, port uint16, key ssh.Signer, peer ssh.PublicKey) error {
	defer l.Close()
	if port == 0 || key == nil || peer == nil {
		return errors.New("port and both identities required")
	}
	raw, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return err
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(12 * time.Second))
	conn, chans, reqs, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{User: "nora-shadow", Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(peer)})
	if err != nil {
		return err
	}
	raw.SetDeadline(time.Time{})
	cli := ssh.NewClient(conn, chans, reqs)
	defer cli.Close()
	c := &Client{sshClient: cli}
	done := make(chan error, 2)
	go func() { c.forwardTCPPort(l, port); done <- errors.New("listener closed") }()
	go func() {
		err := cli.Wait()
		select {
		case done <- err:
		default:
		}
	}()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-t.C:
			raw.SetDeadline(time.Now().Add(15 * time.Second))
			ok, _, err := cli.SendRequest("keepalive@openssh.com", true, nil)
			if err != nil || !ok {
				return errors.New("peer unavailable")
			}
			raw.SetDeadline(time.Time{})
		}
	}
}
