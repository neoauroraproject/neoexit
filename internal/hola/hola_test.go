package hola

import (
	"net"
	"slices"
	"testing"
)

func TestConnectReply(t *testing.T) {
	for reply, ok := range map[string]bool{
		"HTTP/1.1 200 Connection established\r\n\r\n":        true,
		"HTTP/1.0 200 OK\r\nX: y\r\n\r\n":                    true,
		"HTTP/1.1 407 Proxy Authentication Required\r\n\r\n": false,
		"HTTP/1.1 403 Forbidden\r\n\r\n":                     false,
	} {
		a, b := net.Pipe()
		go func() { b.Write([]byte(reply + "stream")); b.Close() }()
		err := readConnectReply(a)
		if (err == nil) != ok {
			t.Errorf("%q: %v", reply, err)
		}
		if ok { // the tunnelled stream is left unread
			buf := make([]byte, 6)
			if n, _ := a.Read(buf); string(buf[:n]) != "stream" {
				t.Errorf("%q: swallowed the stream: %q", reply, buf[:n])
			}
		}
		a.Close()
	}
}

func TestCountries(t *testing.T) {
	if !slices.IsSorted(Countries) || !slices.Contains(Countries, "GB") || slices.Contains(Countries, "UK") {
		t.Errorf("Countries: %v", Countries)
	}
}
