// Package monitor streams sensor frames to the tray's sensor window.
//
// The service runs as SYSTEM and can't show windows, so it serves the touch state as
// text lines on 127.0.0.1. With no window open there are no clients and no frames
// are built at all. A client that can't keep up loses frames; the proxy never waits.
//
//	F b=<mouse buttons>/<buttons for Windows> m=<dx>,<dy> a=<leading finger|-> x=<v|h>
//	  w=<wheel>,<pan> z=<band>,<middle>|- t=<id>:<x>:<y>:<size>:<state>,...
//	E <event code: middle | swipe left|right|up|down>; the window translates it
package monitor

import (
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

// At most this many windows: frames are sent on the mouse's own path. A new one pushes
// the oldest out, so connections nobody reads can't lock the sensor window out.
const maxClients = 4

type Server struct {
	mu      sync.Mutex
	clients map[chan string]net.Conn
	order   []chan string // oldest first
}

// Listen starts serving on 127.0.0.1:port.
func Listen(port int) (*Server, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	s := &Server{clients: map[chan string]net.Conn{}}
	go s.accept(ln)
	return s, nil
}

func (s *Server) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		ch := make(chan string, 64)
		s.mu.Lock()
		for len(s.order) >= maxClients {
			s.clients[s.order[0]].Close() // its serve sees the close and cleans up
			s.drop(s.order[0])
		}
		s.clients[ch] = conn
		s.order = append(s.order, ch)
		s.mu.Unlock()
		log.Printf("sensor window connected")
		go s.serve(conn, ch)
	}
}

func (s *Server) serve(conn net.Conn, ch chan string) {
	defer func() {
		s.mu.Lock()
		s.drop(ch)
		s.mu.Unlock()
		conn.Close()
		log.Printf("sensor window closed")
	}()
	// The window never writes: a read returning means it closed the connection.
	closed := make(chan struct{})
	go func() {
		buf := make([]byte, 1)
		conn.Read(buf)
		close(closed)
	}()
	for {
		select {
		case line := <-ch:
			conn.SetWriteDeadline(time.Now().Add(time.Second))
			if _, err := conn.Write([]byte(line + "\n")); err != nil {
				return
			}
		case <-closed:
			return
		}
	}
}

// drop forgets a client; s.mu is held.
func (s *Server) drop(ch chan string) {
	delete(s.clients, ch)
	for i, c := range s.order {
		if c == ch {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// Active reports whether any window is listening.
func (s *Server) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients) > 0
}

// Publish sends a line to every window; a full queue drops it.
func (s *Server) Publish(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.clients {
		select {
		case ch <- line:
		default:
		}
	}
}
