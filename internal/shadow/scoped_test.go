package shadow

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"golang.org/x/crypto/ssh"
	"io"
	"net"
	"testing"
	"time"
)

func TestScoped(t *testing.T) {
	listen := func() net.Listener {
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	signer := func() ssh.Signer {
		_, k, _ := ed25519.GenerateKey(rand.Reader)
		s, e := ssh.NewSignerFromKey(k)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	a, b := signer(), signer()
	dst, srv, src := listen(), listen(), listen()
	port := uint16(dst.Addr().(*net.TCPAddr).Port)
	addr := srv.Addr().String()
	go ServeScoped(srv, port, a, b.PublicKey())
	go func() {
		c, e := dst.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	if ForwardScoped(listen(), addr, port, b, b.PublicKey()) == nil {
		t.Fatal("wrong server accepted")
	}
	if ForwardScoped(listen(), addr, port, a, a.PublicKey()) == nil {
		t.Fatal("wrong client accepted")
	}
	cli, e := ssh.Dial("tcp", addr, &ssh.ClientConfig{User: "nora-shadow", Auth: []ssh.AuthMethod{ssh.PublicKeys(b)}, HostKeyCallback: ssh.FixedHostKey(a.PublicKey())})
	if e != nil {
		t.Fatal(e)
	}
	defer cli.Close()
	if _, e = cli.Dial("tcp", addr); e == nil {
		t.Fatal("other port allowed")
	}
	if _, _, e = cli.OpenChannel("nora-udp", nil); e == nil {
		t.Fatal("UDP allowed")
	}
	go ForwardScoped(src, addr, port, b, a.PublicKey())
	c, e := net.Dial("tcp", src.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	data := make([]byte, 3<<20)
	rand.Read(data)
	out := make([]byte, len(data))
	go c.Write(data)
	if _, e = io.ReadFull(c, out); e != nil || !bytes.Equal(data, out) {
		t.Fatal("round trip failed", e)
	}
}
