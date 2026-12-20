package smtpd

import (
	"net"
	"net/mail"
	"net/textproto"
	"sync"
	"testing"
	"time"
)

func TestCounterConcurrent(t *testing.T) {
	// Run with -race. Multiple workers must be able to wrap the shared
	// counter without reading another goroutine's intermediate index.
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := 0; j < 100*len(_charset); j++ {
				if len(getCounter()) != 1 {
					t.Error("expected one counter character")
					return
				}
			}
		}()
	}
	workers.Wait()
}

func TestTransactionRequiresEnvelope(t *testing.T) {
	var checked, delivered int
	s := NewServer(func(*Message) error {
		delivered++
		return nil
	})
	s.OnRcpt = func(_ []*mail.Address, c *Conn, _ string) error {
		checked++
		if c.FromAddr == nil {
			t.Error("recipient callback received no sender")
		}
		return nil
	}

	server, client := net.Pipe()
	defer client.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan error, 1)
	go func() {
		done <- s.HandleSMTP(&Conn{
			Conn: server, server: s, Logger: s.Logger, MaxSize: s.MaxSize,
			ReadTimeout: s.ReadTimeout, WriteTimeout: s.WriteTimeout,
		})
	}()
	c := textproto.NewConn(client)
	command := func(line string, want int) {
		t.Helper()
		if line != "" {
			if err := c.PrintfLine("%s", line); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := c.ReadResponse(want); err != nil {
			t.Fatalf("%q: want %d: %v", line, want, err)
		}
	}
	const sender = "MAIL FROM:<sender@example.test>"
	const recipient = "RCPT TO:<inbox@example.test>"
	command("", 220)
	command("EHLO localhost", 250)
	command(recipient, 503)
	command("DATA", 503)
	command(sender, 250)
	command("DATA", 503)
	command(recipient, 250)
	command("RSET", 250)
	command(recipient, 503)
	command("MAIL FROM:invalid", 501)
	command(recipient, 503)
	command("DATA", 503)

	// The same connection remains usable after a sequence error.
	command(sender, 250)
	command(recipient, 250)
	command("DATA", 354)
	command("From: sender@example.test\r\nTo: inbox@example.test\r\n\r\nTest\r\n.", 250)
	command("DATA", 503)
	command("QUIT", 221)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if checked != 1 || delivered != 1 {
		t.Fatalf("got %d recipient checks and %d deliveries, want one each", checked, delivered)
	}
}
