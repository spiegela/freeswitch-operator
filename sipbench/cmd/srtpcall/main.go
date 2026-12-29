// Command srtpcall is the far ends of hack/check-srtp-call.sh: two TLS peers of the edge (one that requires SRTP, one
// with plain RTP alone) and the backend behind it. It places calls to both and from the first, and checks both ends
// hear each other's tone.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/script"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/uas"
)

const (
	edge, fleet               = "172.30.56.10", "172.30.56.20"
	pbx, flexible, backend    = "172.30.56.30", "172.30.56.31", "172.30.56.32"
	callerHz, calleeHz        = 1000.0, 500.0
	talk                      = 1500 * time.Millisecond
	callerNumber, trunkNumber = "+15550100", "+15550199"
)

// heard is what the called end of a call got: the offer's audio sections, and the caller's tone.
type heard struct {
	offer string
	tones []float64
	ended bool
	err   error
}

type end struct {
	name  string
	dg    *diago.Diago
	calls chan heard
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "srtpcall:", err)
		os.Exit(1)
	}
}

// listen serves calls at tr: each is answered and played calleeHz, and what it heard goes to calls.
func listen(ctx context.Context, name string, tr diago.Transport) (*end, error) {
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("srtpcall-"+name), sipgo.WithUserAgenTLSConfig(tr.TLSConf))
	if err != nil {
		return nil, err
	}
	e := &end{name: name, calls: make(chan heard, 1), dg: diago.NewDiago(ua, diago.WithTransport(tr),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioUlaw, media.CodecTelephoneEvent8000}}),
		diago.WithLogger(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))))}
	return e, e.dg.ServeBackground(ctx, func(d *diago.DialogServerSession) {
		h := heard{offer: audio(string(d.InviteRequest.Body()))}
		h.tones, h.err = answer(d)
		select {
		case <-d.Context().Done():
			h.ended = true
		case <-time.After(5 * time.Second):
		}
		e.calls <- h
	})
}

func answer(d *diago.DialogServerSession) ([]float64, error) {
	m, err := d.Answer(diago.AnswerOptions{})
	if err != nil {
		return nil, err
	}
	return speak(d.Context(), m, calleeHz, callerHz)
}

// speak plays hz and returns which of the call's tones came back.
func speak(ctx context.Context, m *diago.DialogMedia, hz, other float64) ([]float64, error) {
	eng, err := script.Start(m, []float64{hz, other})
	if err != nil {
		return nil, err
	}
	err = eng.PlayTone(ctx, hz, talk)
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return eng.Heard(10), err
}

// audio is the profile of each audio section in an SDP, with +keys when it has them.
func audio(sdp string) string {
	var out []string
	for l := range strings.Lines(sdp) {
		f := strings.Fields(l)
		switch {
		case strings.HasPrefix(l, "m=audio") && len(f) > 2:
			out = append(out, f[2])
		case strings.HasPrefix(l, "a=crypto:") && len(out) > 0 && !strings.HasSuffix(out[len(out)-1], "+keys"):
			out[len(out)-1] += "+keys"
		}
	}
	return strings.Join(out, " ")
}

// call places a call from one end to another through the edge. offered is what the called end must have been offered,
// answered what the caller must have been answered.
func call(ctx context.Context, name string, from, to *end, uri sip.Uri, transport, offered, answered string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	got := ""
	caller := &sip.FromHeader{Address: sipURI(callerNumber, from.name+".example.test", 0),
		Params: sip.HeaderParams{{K: "tag", V: sip.GenerateTagN(16)}}}
	d, m, err := from.dg.Invite(ctx, uri, diago.InviteOptions{Transport: transport, Headers: []sip.Header{caller},
		OnResponse: func(res *sip.Response) error {
			if res.StatusCode == sip.StatusOK {
				got = audio(string(res.Body()))
			}
			return nil
		}})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer func() { _ = d.Close() }()
	tones, err := speak(ctx, m, callerHz, calleeHz)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := uas.HangupClient(ctx, d); err != nil {
		return fmt.Errorf("%s: hanging up: %w", name, err)
	}
	var h heard
	select {
	case h = <-to.calls:
	case <-ctx.Done():
		return fmt.Errorf("%s: %s never had the call", name, to.name)
	}
	switch {
	case h.err != nil:
		return fmt.Errorf("%s: %s: %w", name, to.name, h.err)
	case h.offer != offered || got != answered:
		return fmt.Errorf("%s: %s was offered %q, want %q; %s was answered %q, want %q",
			name, to.name, h.offer, offered, from.name, got, answered)
	case !slices.Contains(tones, calleeHz) || !slices.Contains(h.tones, callerHz):
		return fmt.Errorf("%s: %s heard %v, %s heard %v", name, from.name, tones, to.name, h.tones)
	case !h.ended:
		return fmt.Errorf("%s: the BYE never reached %s", name, to.name)
	}
	fmt.Printf("ok    %-34s offered %s, answered %s; tones heard both ways; BYE arrived\n", name, h.offer, got)
	return nil
}

func sipURI(user, host string, port int) sip.Uri {
	return sip.Uri{Scheme: "sip", User: user, Host: host, Port: port}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	cert, err := tls.LoadX509KeyPair("/tables/pbx.crt", "/tables/pbx.key")
	if err != nil {
		return err
	}
	root, err := os.ReadFile("/tables/root.pem")
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(root)
	// The name the edge's certificate must hold, whatever address it is dialled at.
	conf := &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, ServerName: "sbc.example.test",
		MinVersion: tls.VersionTLS12}

	peer := func(name, addr string, srtp int) (*end, error) {
		return listen(ctx, name, diago.Transport{Transport: "tls", BindHost: addr, BindPort: 5061,
			TLSConf: conf, TLSURINoSIPS: true, MediaSRTP: srtp})
	}
	secure, err := peer("pbx", pbx, 1)
	if err != nil {
		return err
	}
	plain, err := peer("flexible", flexible, 0)
	if err != nil {
		return err
	}
	app, err := listen(ctx, "backend", diago.Transport{Transport: "udp", BindHost: backend, BindPort: 5070})
	if err != nil {
		return err
	}
	in := sipURI(trunkNumber, edge, 5061)
	out := func(user string) sip.Uri { return sipURI(user, fleet, 5080) }
	const savp, avp, best = "RTP/SAVP+keys", "RTP/AVP", "RTP/AVP+keys"
	// Its connection leaves from pbx's address (the container's first), so the edge takes it for that peer.
	refused := func() error {
		_, _, err := plain.dg.Invite(ctx, in, diago.InviteOptions{Transport: "tls"})
		var res *sipgo.ErrDialogResponse
		if !errors.As(err, &res) || res.Res.StatusCode != sip.StatusNotAcceptableHere || res.Res.Reason != "SRTP Required" {
			return fmt.Errorf("a plain offer from the peer that requires SRTP: want 488 SRTP Required, got %w", err)
		}
		fmt.Println("ok    a plain offer from it                488 SRTP Required")
		return nil
	}
	return errors.Join(
		call(ctx, "from the peer that requires SRTP", secure, app, in, "tls", avp, savp),
		call(ctx, "to it", app, secure, out("+15510000"), "udp", savp, avp),
		refused(),
		call(ctx, "to an optional peer without SRTP", app, plain, out("+15520000"), "udp", best, avp),
	)
}
