// Command mockivr is an IVR application for the edge's mod_httapi (docs/ivr.md): it plays a prompt, collects four keys,
// and on 1234 transfers the caller to the user "target". It keeps nothing between requests: where the call has got to
// rides in the params FreeSWITCH posts back, so any replica can answer any of a call's requests.
package main

import (
	"encoding/xml"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"
)

type document struct {
	XMLName   xml.Name   `xml:"document"`
	Type      string     `xml:"type,attr"`
	Params    *params    `xml:"params"`
	Variables *variables `xml:"variables"`
	Work      work       `xml:"work"`
}

// params come back with every later request of the call.
type params struct {
	Step     string `xml:"step"`
	Outbound string `xml:"outbound"`
}

// variables are set on the caller's channel before the work runs.
type variables struct {
	HangupAfterBridge bool `xml:"hangup_after_bridge"`
	ContinueOnFail    bool `xml:"continue_on_fail"`
}

// work runs in this order.
type work struct {
	Execute     *execute     `xml:"execute"`
	GetVariable *getVariable `xml:"getVariable"`
	Hangup      *struct{}    `xml:"hangup"`
}

type execute struct {
	Application string `xml:"application,attr"`
	Data        string `xml:"data,attr"`
}

type getVariable struct {
	Name string `xml:"name,attr"`
}

func next(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A param set more than once can be posted once per value, oldest first.
	last := func(name string) string {
		if v := r.PostForm[name]; len(v) > 0 {
			return v[len(v)-1]
		}
		return ""
	}
	step, digits := last("step"), last("ivr_digits")
	slog.Info("request", "session", last("session_id"), "step", step, "digits", digits, "exiting", last("exiting"))

	doc := document{Type: "xml/freeswitch-httapi"}
	switch {
	case last("exiting") == "true": // the call has ended; nothing to run
	case step == "":
		doc.Params = &params{Step: "digits", Outbound: last("variable_edge_outbound")}
		doc.Work.Execute = &execute{Application: "play_and_get_digits",
			Data: "4 4 1 5000 # tone_stream://%(1500,0,1000) silence_stream://1 ivr_digits .+ 2000"}
		doc.Work.GetVariable = &getVariable{Name: "ivr_digits"}
	case step == "digits" && digits == "1234":
		doc.Params = &params{Step: "done", Outbound: last("outbound")}
		doc.Variables = &variables{ContinueOnFail: true}
		doc.Work.Execute = &execute{Application: "bridge", Data: "sofia/trunks/target@" + last("outbound")}
	default:
		doc.Work.Hangup = &struct{}{}
	}
	out, err := xml.Marshal(doc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	_, _ = w.Write(out)
}

func main() {
	addr := flag.String("http", "0.0.0.0:8090", "listen address")
	flag.Parse()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /ivr", next)
	s := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := s.ListenAndServe(); err != nil {
		slog.Error("mockivr", "error", err)
		os.Exit(1)
	}
}
