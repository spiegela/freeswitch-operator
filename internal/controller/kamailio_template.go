package controller

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
	"text/template"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

//go:embed kamailio.cfg.tmpl
var kamailioConfigTemplate string

var kamailioConfig = template.Must(template.New("kamailio.cfg").Parse(kamailioConfigTemplate))

// kamailioConfigData is what the rendered kamailio.cfg depends on. Anything here is on the restart list: a change
// rolls the Kamailio pods. Per-pod values (the advertised and private addresses) are passed with -A at start, and
// the destinations and the peers' sources live in tables, which reload live.
type kamailioConfigData struct {
	Name           string
	SIPPort        int32
	RPCPort        int32
	MetricsPort    int32
	DispatcherList string
	// TablesDir is the db_text directory: the dispatcher list's, with the permissions address table beside it.
	TablesDir string
	// Sets are the dispatcher set IDs in priority order.
	Sets []int32
	// Capture is spec.capture: where HEP copies of every SIP message go. Nil sends none.
	Capture *sipv1alpha1.SIPCaptureSpec
	// TLS is spec.tls's listener, once a certificate is served: Kamailio doesn't start with a TLS listener and no
	// certificate. Nil: no TLS. tls.cfg itself, the Peers' profiles and the certificate are tables (TablesDir).
	TLS *kamailioTLSConfig
}

// kamailioTLSConfig is the TLS listener: its port, and the name it is advertised by.
type kamailioTLSConfig struct {
	Port       int32
	ServerName string
}

// CaptureID is the capture's HEP capture ID, 1 when unset.
func (d kamailioConfigData) CaptureID() int64 {
	if d.Capture == nil || d.Capture.CaptureID == 0 {
		return 1
	}
	return d.Capture.CaptureID
}

// Rules is the ds_select_routes rule string: every set, in priority order, round-robin (algorithm 4) within each.
func (d kamailioConfigData) Rules() string {
	rules := make([]string, len(d.Sets))
	for i, id := range d.Sets {
		rules[i] = strconv.Itoa(int(id)) + "=4"
	}
	return strings.Join(rules, ";")
}

func renderKamailioConfig(d kamailioConfigData) (string, error) {
	var b strings.Builder
	if err := kamailioConfig.Execute(&b, d); err != nil {
		return "", fmt.Errorf("rendering kamailio.cfg: %w", err)
	}
	return b.String(), nil
}
