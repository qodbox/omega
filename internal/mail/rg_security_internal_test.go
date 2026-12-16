package mail

import (
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestSTARTTLSRefusesOldProtocols(t *testing.T) {
	config := tlsConfig("smtp.example.test")
	if config.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %x, want TLS 1.2", config.MinVersion)
	}
	if config.ServerName != "smtp.example.test" || config.InsecureSkipVerify {
		t.Errorf("the relay's certificate is not checked against its name: %+v", config)
	}
}

// A relay that greets, then never answers, used to hold Send forever: only
// the dial had a timeout.
func TestSMTPExchangeIsBounded(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		_, _ = connection.Write([]byte("220 stalling ESMTP\r\n"))
		<-release
	}()

	port := listener.Addr().(*net.TCPAddr).Port
	mailer := New(Config{Driver: "smtp", Host: "127.0.0.1", Port: port, From: "app@example.test", Timeout: 100 * time.Millisecond}, zerolog.Nop())

	done := make(chan error, 1)
	go func() { done <- mailer.Send(Message{To: []string{"user@example.test"}, Subject: "s", Text: "t"}) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Send succeeded against a relay that never answered")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send is still waiting on a stalled relay")
	}
}
