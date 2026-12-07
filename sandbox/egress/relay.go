package egress

import (
	"io"
	"log"
	"net"
	"sync"
)

// Relay forwards a published TCP port to a loopback-only service in the same
// container (Chromium's DevTools endpoint binds 127.0.0.1).
func Relay(listen, target string) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	log.Printf("relay listening on %s -> %s", listen, target)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go relayConn(conn, target)
	}
}

func relayConn(client net.Conn, target string) {
	defer client.Close()
	up, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer up.Close()
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			client.Close()
			up.Close()
		})
	}
	go func() { _, _ = io.Copy(up, client); closeBoth() }()
	_, _ = io.Copy(client, up)
	closeBoth()
}
