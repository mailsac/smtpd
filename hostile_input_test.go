package smtpd

import (
	"crypto/tls"
	"errors"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

// startTestServer listens on a free local port, through the same accept loop as production.
func startTestServer(t *testing.T, s *Server) string {
	t.Helper()
	s.Logger = quietLogger()
	go s.ListenAndServe("127.0.0.1:0")
	WaitUntilAlive(s)
	for i := 0; i < 100 && s.Address() == ""; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { s.Close() })
	return s.Address()
}

type testClient struct {
	t *testing.T
	c *textproto.Conn
}

func dialTestServer(t *testing.T, addr string) *testClient {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("server stopped accepting connections: %v", err)
	}
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	c := &testClient{t, textproto.NewConn(nc)}
	t.Cleanup(func() { c.c.Close() })
	c.command("", 220)
	c.command("EHLO localhost", 250)
	return c
}

func (c *testClient) command(line string, want int) {
	c.t.Helper()
	if line != "" {
		if err := c.c.PrintfLine("%s", line); err != nil {
			c.t.Fatal(err)
		}
	}
	if code, msg, err := c.c.ReadResponse(want); err != nil {
		if len(line) > 60 {
			line = line[:60] + "..."
		}
		c.t.Fatalf("%q: want %d, got %d %s: %v", line, want, code, msg, err)
	}
}

func (c *testClient) send(message string, want int) {
	c.t.Helper()
	c.command("MAIL FROM:<sender@example.test>", 250)
	c.command("RCPT TO:<inbox@example.test>", 250)
	c.command("DATA", 354)
	c.command(message+"\r\n.", want)
}

const ordinaryMessage = "From: sender@example.test\r\nTo: inbox@example.test\r\n\r\nTest"

// An address group with nobody in it is valid syntax, so parsing gives no error and no sender.
func TestFromHeaderWithoutAnAddressIsRefused(t *testing.T) {
	delivered := 0
	s := NewServer(func(*Message) error { delivered++; return nil })
	c := dialTestServer(t, startTestServer(t, s))
	for _, from := range []string{"x:;", "undisclosed-recipients:;", ""} {
		c.send("From: "+from+"\r\nTo: inbox@example.test\r\n\r\nTest", 554)
	}
	if delivered != 0 {
		t.Fatalf("delivered %d messages without a sender", delivered)
	}
	// Same connection still works.
	c.send(ordinaryMessage, 250)
	if delivered != 1 {
		t.Fatalf("want 1 delivery, got %d", delivered)
	}
}

// Whatever goes wrong with one message, the other connections and the process carry on.
func TestPanicEndsOnlyItsOwnConnection(t *testing.T) {
	s := NewServer(func(m *Message) error {
		if strings.Contains(m.Subject, "boom") {
			panic("handler bug")
		}
		return nil
	})
	reported := make(chan interface{}, 1)
	s.OnPanic = func(r interface{}) { reported <- r }
	addr := startTestServer(t, s)
	bystander := dialTestServer(t, addr)
	bystander.command("MAIL FROM:<sender@example.test>", 250)

	unlucky := dialTestServer(t, addr)
	unlucky.send("Subject: boom\r\n"+ordinaryMessage, 451)
	if _, err := unlucky.c.ReadLine(); err == nil {
		t.Fatal("connection stayed open after a panic")
	}
	select {
	case r := <-reported:
		if r != "handler bug" {
			t.Fatalf("OnPanic got %v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnPanic was not called")
	}

	bystander.command("RCPT TO:<inbox@example.test>", 250)
	bystander.command("DATA", 354)
	bystander.command(ordinaryMessage+"\r\n.", 250)
	dialTestServer(t, addr).send(ordinaryMessage, 250)
}

// After STARTTLS the reply has to go through the encrypted connection.
func TestPanicAfterStartTLS(t *testing.T) {
	s := NewServer(func(*Message) error { panic("handler bug") })
	s.TLSConfig = TestingTLSConfig()
	addr := startTestServer(t, s)
	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.StartTLS(&tls.Config{InsecureSkipVerify: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Mail("sender@example.test"); err != nil {
		t.Fatal(err)
	}
	if err := c.Rcpt("inbox@example.test"); err != nil {
		t.Fatal(err)
	}
	w, err := c.Data()
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte(ordinaryMessage))
	var reply *textproto.Error
	if err := w.Close(); !errors.As(err, &reply) || reply.Code != 451 {
		t.Fatalf("want 451, got %v", err)
	}
	dialTestServer(t, addr)
}
