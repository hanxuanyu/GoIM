package core

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

type segmentRecorder struct {
	net.Conn
	writes []int
}

func (c *segmentRecorder) Write(b []byte) (int, error) {
	c.writes = append(c.writes, len(b))
	return c.Conn.Write(b)
}

func TestGoIMClientHelloFitsOneSmallSegment(t *testing.T) {
	_, clientKey, _ := ed25519.GenerateKey(nil)
	_, serverKey, _ := ed25519.GenerateKey(nil)
	clientConfig, err := tlsIdentity(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig, err := tlsIdentity(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		server := tls.Server(raw, serverConfig)
		_ = server.Handshake()
		_, _ = io.Copy(io.Discard, server)
		server.Close()
	}()
	raw, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	recorder := &segmentRecorder{Conn: raw}
	client := tls.Client(recorder, clientConfig)
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	if len(recorder.writes) == 0 || recorder.writes[0] > 536 {
		t.Fatalf("ClientHello writes = %v; want the first flight within one minimum-MSS segment", recorder.writes)
	}
}

func TestGoIMHandshakeToleratesPeerClockSkew(t *testing.T) {
	_, clientKey, _ := ed25519.GenerateKey(nil)
	_, serverKey, _ := ed25519.GenerateKey(nil)
	clientConfig, _ := tlsIdentity(clientKey)
	serverConfig, _ := tlsIdentity(serverKey)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(48 * time.Hour), NotAfter: time.Now().Add(72 * time.Hour)}
	der, err := x509.CreateCertificate(nil, template, template, serverKey.Public(), serverKey)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: serverKey}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverDone := make(chan error, 1)
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		server := tls.Server(raw, serverConfig)
		serverDone <- server.Handshake()
		server.Close()
	}()
	client, err := tls.Dial("tcp", listener.Addr().String(), clientConfig)
	if err != nil {
		t.Fatalf("handshake with a peer whose clock runs two days ahead: %v", err)
	}
	client.Close()
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(clientConfig.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if !cert.NotBefore.Equal(certificateEpoch) {
		t.Fatalf("certificate starts %v; want the fixed epoch so older peers with slow clocks accept it", cert.NotBefore)
	}
}

func TestGoIMConnectReportsWhyTheHandshakeStopped(t *testing.T) {
	a := testNode(t, "甲")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		raw, err := listener.Accept()
		if err == nil {
			raw.Close()
		}
	}()
	err = a.connectGoIM(listener.Addr().String(), "")
	if err == nil || !strings.Contains(err.Error(), "未完成 GoIM TLS 握手（TLS 握手: ") {
		t.Fatalf("connect error = %v; want the TLS stage and its cause", err)
	}
}
