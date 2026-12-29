// Package mailtest is a local SMTP stand-in that keeps what it receives, for tests and local runs.
package mailtest

import (
	"net"
	"net/textproto"
	"strings"
	"sync"
)

// Received is one message: its envelope recipient and its raw data.
type Received struct {
	To   string
	Data string
}

type Server struct {
	ln       net.Listener
	mu       sync.Mutex
	messages []Received
	refuse   func(to string) bool
	// OnMessage, when set, is called for each message as it arrives.
	OnMessage func(Received)
	// HangUp closes the connection once a message is taken, before the client says QUIT.
	HangUp bool
}

// Start listens on addr (use 127.0.0.1:0 for any free port).
func Start(addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln}
	go s.serve()
	return s, nil
}

func (s *Server) Addr() string { return s.ln.Addr().String() }

func (s *Server) Close() error { return s.ln.Close() }

func (s *Server) Messages() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Received(nil), s.messages...)
}

// Refuse turns away every message to an address f picks, from now on; nil takes them all.
func (s *Server) Refuse(f func(to string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = f
}

func (s *Server) refused(to string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refuse != nil && s.refuse(to)
}

func (s *Server) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	tp := textproto.NewConn(conn)
	tp.PrintfLine("220 mailtest ready")
	var to string
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch cmd {
		case "EHLO", "HELO":
			tp.PrintfLine("250 mailtest")
		case "MAIL":
			to = ""
			tp.PrintfLine("250 ok")
		case "RCPT":
			if i := strings.Index(line, "<"); i >= 0 {
				to = strings.TrimSuffix(line[i+1:], ">")
			}
			if s.refused(to) {
				tp.PrintfLine("451 try again later")
				continue
			}
			tp.PrintfLine("250 ok")
		case "DATA":
			tp.PrintfLine("354 go ahead")
			data, err := tp.ReadDotLines()
			if err != nil {
				return
			}
			msg := Received{To: to, Data: strings.Join(data, "\n")}
			s.mu.Lock()
			s.messages = append(s.messages, msg)
			on := s.OnMessage
			s.mu.Unlock()
			if on != nil {
				on(msg)
			}
			tp.PrintfLine("250 queued")
			if s.HangUp {
				return
			}
		case "RSET", "NOOP":
			tp.PrintfLine("250 ok")
		case "QUIT":
			tp.PrintfLine("221 bye")
			return
		default:
			tp.PrintfLine("502 not implemented")
		}
	}
}
