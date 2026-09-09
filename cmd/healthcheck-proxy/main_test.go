package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

func TestPortInLine(t *testing.T) {
	cases := []struct {
		name string
		line string
		port int
		want bool
	}{
		{"linux listen", "tcp        0      0 0.0.0.0:8080            0.0.0.0:*               LISTEN", 8080, true},
		{"linux loopback", "tcp        0      0 127.0.0.1:5432          0.0.0.0:*               LISTEN", 5432, true},
		{"linux other port", "tcp        0      0 127.0.0.1:5432          0.0.0.0:*               LISTEN", 9090, false},
		{"ipv6 listen", "tcp6       0      0 :::8080                 :::*                    LISTEN", 8080, true},
		{"darwin dotted", "tcp4       0      0  127.0.0.1.8080         *.*                    LISTEN", 8080, true},
		{"windows listening", "  TCP    0.0.0.0:8080           0.0.0.0:0              LISTENING", 8080, true},

		// A shorter port must not match a longer one that merely ends with it.
		{"80 vs 8080 linux", "tcp        0      0 0.0.0.0:8080            0.0.0.0:*               LISTEN", 80, false},
		{"80 vs 8080 ipv6", "tcp6       0      0 :::8080                 :::*                    LISTEN", 80, false},
		{"80 vs 8080 darwin", "tcp4       0      0  127.0.0.1.8080         *.*                    LISTEN", 80, false},
		{"80 vs 8080 windows", "  TCP    0.0.0.0:8080           0.0.0.0:0              LISTENING", 80, false},
		{"2 vs 22", "tcp        0      0 0.0.0.0:22              0.0.0.0:*               LISTEN", 2, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := portInLine(tc.line, tc.port); got != tc.want {
				t.Errorf("portInLine(%q, %d) = %v, want %v", tc.line, tc.port, got, tc.want)
			}
		})
	}
}

func TestNetstatInterpretIgnoresNonListeningLines(t *testing.T) {
	p, err := newNetstatProbe()
	if err != nil {
		t.Skipf("netstat unavailable: %v", err)
	}

	output := []byte(strings.Join([]string{
		"tcp        0      0 0.0.0.0:22              0.0.0.0:*               LISTEN",
		"tcp        0      0 127.0.0.1:41234         127.0.0.1:8080          ESTABLISHED",
	}, "\n"))

	// 8080 appears only as the remote end of an established connection.
	up, err := p.interpret(8080, output)
	if err != nil {
		t.Fatalf("interpret: %v", err)
	}
	if up {
		t.Error("interpret reported 8080 as listening, but it only appears in an ESTABLISHED line")
	}

	if up, err = p.interpret(22, output); err != nil || !up {
		t.Errorf("interpret(22) = %v, %v; want true, nil", up, err)
	}
}

func TestConnectProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	up, err := connectProbe{}.Check(ctx, port)
	if err != nil {
		t.Fatalf("Check on open port: %v", err)
	}
	if !up {
		t.Error("Check reported an open port as down")
	}

	ln.Close()

	if up, err = (connectProbe{}).Check(ctx, port); err != nil {
		t.Fatalf("Check on closed port: %v", err)
	} else if up {
		t.Error("Check reported a closed port as up")
	}
}

func TestResolveProbe(t *testing.T) {
	if _, _, err := resolveProbe("bogus"); err == nil {
		t.Error("resolveProbe accepted an unknown method")
	}

	p, desc, err := resolveProbe("connect")
	if err != nil {
		t.Fatalf("resolveProbe(connect): %v", err)
	}
	if _, ok := p.(*connectProbe); !ok {
		t.Errorf("resolveProbe(connect) returned %T, want *connectProbe", p)
	}
	if desc == "" {
		t.Error("resolveProbe returned an empty description")
	}
}

func TestRemoteHost(t *testing.T) {
	if got := remoteHost(nil); got != "unknown" {
		t.Errorf("remoteHost(nil) = %q, want %q", got, "unknown")
	}

	addr := &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 5555}
	if got := remoteHost(addr); got != "10.1.2.3" {
		t.Errorf("remoteHost(%v) = %q, want %q", addr, got, "10.1.2.3")
	}
}
