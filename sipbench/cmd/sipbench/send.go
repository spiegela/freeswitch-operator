package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/rawsip"
)

// send sends one raw SIP message over UDP and prints each message that comes back within -wait, one per line: a
// response as "<code> <reason>", a request as "<method> <uri>": sipbench send -to <host:port> (the message, a raw
// scenario's template, in SIPBENCH_SEND_MESSAGE).
// The runner starts it in a pod on a node, for a raw message that must come from somewhere other than the runner.
func send(args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	to := fs.String("to", "", "where to send it, host:port")
	wait := fs.Duration("wait", 3*time.Second, "how long to listen for answers")
	bench := fs.String("bench", "", "the {{bench}} value")
	crlf := fs.Bool("crlf", true, "turn the template's line ends into CRLF")
	_ = fs.Parse(args)
	tmpl := os.Getenv("SIPBENCH_SEND_MESSAGE")
	if *to == "" || tmpl == "" {
		return errors.New("send needs -to and SIPBENCH_SEND_MESSAGE")
	}
	conn, err := rawsip.Dial(context.Background(), "udp", *to)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	host, port, _ := net.SplitHostPort(conn.Local())
	msg, err := rawsip.Fill(tmpl, map[string]string{
		"edge": *to, "local": conn.Local(), "localHost": host, "localPort": port, "transport": "UDP",
		"branch": "z9hG4bK" + rawsip.Token(8), "callId": rawsip.Token(8) + "@sipbench", "tag": rawsip.Token(4),
		"bench": *bench,
	}, *crlf)
	if err != nil {
		return err
	}
	if err := conn.Send(msg); err != nil {
		return err
	}
	deadline := time.Now().Add(*wait)
	for {
		m, err := conn.Recv(deadline)
		if err != nil {
			return nil // the wait is over
		}
		fmt.Println(strings.TrimSpace(m.StatusLine()))
	}
}
