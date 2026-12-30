// Package mock is the bench's stand-in for whatever sits behind the edge, and for its peers (see
// peer.go). It answers each call by running the script of the route its called user names, records what
// it received, and exposes those records over HTTP so the runner can check them.
package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"gopkg.in/yaml.v3"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/script"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/uas"
)

// Config is the mock backend's behaviour.
type Config struct {
	// DetectHz are the tone frequencies the mock listens for on every call.
	DetectHz []float64 `yaml:"detectHz" json:"detectHz"`
	// DefaultRoute answers calls whose user matches no route. Empty means such calls are rejected with 404.
	DefaultRoute string `yaml:"defaultRoute,omitempty" json:"defaultRoute,omitempty"`
	// HoldMs is how long an answered call stays up after its script ends, waiting for the other end.
	HoldMs int `yaml:"holdMs,omitempty" json:"holdMs,omitempty"`
	// Routes maps the called user (the Request-URI user part) to a script. A route named "*" takes the users no
	// other route names.
	Routes map[string]Route `yaml:"routes" json:"routes"`
}

// Route is the script for calls to one user, and how the user behaves as a peer (see peer.go).
type Route struct {
	Steps []script.Step `yaml:"steps" json:"steps"`
	// Require refuses calls whose Request-URI, To or From the peer wouldn't take.
	Require *Require `yaml:"require,omitempty" json:"require,omitempty"`
	// Challenge asks for digest credentials on every call and registration without them.
	Challenge *Challenge `yaml:"challenge,omitempty" json:"challenge,omitempty"`
	// Registrar keeps registrations for the user and sends its calls on to them; Steps then run on the caller's
	// leg once a contact has answered.
	Registrar *Registrar `yaml:"registrar,omitempty" json:"registrar,omitempty"`
	// Refer answers a REFER as scripted, instead of carrying it out (see Require.ReferTo).
	Refer *Refer `yaml:"refer,omitempty" json:"refer,omitempty"`
}

// Validate checks the route's script and peer settings.
func (r Route) Validate() error {
	if len(r.Steps) == 0 {
		return fmt.Errorf("no steps")
	}
	if err := script.Validate(r.Steps, true); err != nil {
		return err
	}
	if r.Challenge != nil {
		if err := r.Challenge.validate(); err != nil {
			return err
		}
	}
	if r.Refer != nil {
		if err := r.Refer.validate(); err != nil {
			return err
		}
	}
	if r.Registrar != nil {
		return r.Registrar.validate()
	}
	return nil
}

// Validate checks every route.
func (c *Config) Validate() error {
	for name, r := range c.Routes {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("route %q: %w", name, err)
		}
	}
	if c.DefaultRoute != "" {
		if _, ok := c.Routes[c.DefaultRoute]; !ok {
			return fmt.Errorf("defaultRoute %q is not a route", c.DefaultRoute)
		}
	}
	return nil
}

func (c *Config) clone() *Config {
	out := *c
	out.DetectHz = append([]float64(nil), c.DetectHz...)
	out.Routes = make(map[string]Route, len(c.Routes))
	for k, v := range c.Routes {
		v.Steps = append([]script.Step(nil), v.Steps...)
		out.Routes[k] = v
	}
	return &out
}

// ParseConfig reads YAML (JSON is valid YAML).
func ParseConfig(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && err != io.EOF {
		return nil, err
	}
	if c.Routes == nil {
		c.Routes = map[string]Route{}
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// LoadConfig reads a config file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Server answers calls and serves the control API.
type Server struct {
	log     *slog.Logger
	initial *Config
	store   *uas.Store

	mu  sync.RWMutex
	cfg *Config
	// runs holds route overrides per run (see uas.RunOf), so concurrent runners don't see each other's.
	runs map[string]map[string]Route
	// bindings are registrar routes' registrations, by run and user.
	bindings map[string]map[string][]binding
	// challenged counts the challenges sent per Call-ID, for the record of the call that then gets through.
	// shortcut: a call never retried leaves its count here until /reset; bound it if the mock ever runs for long
	// under real traffic.
	challenged map[string]int
	// up holds each call while it is up, by dialog ID, with its route, for the REFERs sent in it.
	up map[string]upCall

	// Diago places the calls registrar routes send on to their contacts. Set it before serving.
	Diago *diago.Diago
}

type upCall struct {
	d     *diago.DialogServerSession
	route Route
}

// NewServer starts from cfg; POST /reset returns to it.
func NewServer(cfg *Config, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{log: log, initial: cfg.clone(), cfg: cfg.clone(), store: &uas.Store{}, runs: map[string]map[string]Route{},
		bindings: map[string]map[string][]binding{}, challenged: map[string]int{},
		up: map[string]upCall{}}
}

// Store exposes the call records.
func (s *Server) Store() *uas.Store { return s.store }

func (s *Server) config() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// route picks the route for a call to user in run: the run's own routes first, then the config's, then the same
// for "*".
func (s *Server) route(run, user string) (*Config, Route, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, name := range []string{user, "*"} {
		if r, ok := s.runs[run][name]; ok && run != "" {
			return s.cfg, r, true
		}
		if r, ok := s.cfg.Routes[name]; ok {
			return s.cfg, r, true
		}
	}
	return s.cfg, Route{}, false
}

// HandleCall answers one call. Pass it to diago's Serve.
func (s *Server) HandleCall(d *diago.DialogServerSession) {
	user := d.InviteRequest.Recipient.User
	run := ""
	if h := d.InviteRequest.GetHeader(uas.BenchCallHeader); h != nil {
		run = uas.RunOf(h.Value())
	}
	name := user
	cfg, route, ok := s.route(run, user)
	if !ok && cfg.DefaultRoute != "" {
		name, route, ok = cfg.DefaultRoute, cfg.Routes[cfg.DefaultRoute], true
	}
	reject := func(code int, reason string) []script.Step {
		return []script.Step{{Reject: &script.Reject{Code: code, Reason: reason}}}
	}
	steps, refused := route.Steps, true
	if !ok {
		name = ""
		steps = reject(404, "No such route")
	} else if code, reason := route.Require.refuse(d.InviteRequest); code != 0 {
		steps = reject(code, reason)
	} else {
		refused = false
	}
	callID := d.InviteRequest.CallID().Value()
	if ch := route.Challenge; ch != nil {
		if !ch.authorized(d.InviteRequest) {
			// No record: the call is the INVITE that comes back with credentials. Counted before answering, or
			// the retry can arrive first.
			s.mu.Lock()
			s.challenged[callID]++
			s.mu.Unlock()
			code, reason, h := ch.ask()
			_ = d.Respond(code, reason, nil, h)
			return
		}
	}
	s.mu.Lock()
	challenged := s.challenged[callID]
	delete(s.challenged, callID)
	s.mu.Unlock()
	if route.Registrar != nil && !refused {
		leg := s.deliver(d, run, user, route.Registrar)
		if leg == nil {
			steps = reject(480, "Temporarily Unavailable: no contact took the call")
		} else {
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = uas.HangupClient(ctx, leg)
				_ = leg.Close()
			}()
		}
	}
	s.mu.Lock()
	s.up[d.ID] = upCall{d, route}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.up, d.ID)
		s.mu.Unlock()
	}()
	hold := time.Duration(cfg.HoldMs) * time.Millisecond
	uas.Handle(d, name, steps, s.store, uas.Options{DetectHz: cfg.DetectHz, Hold: hold, Log: s.log,
		Challenged: challenged, OnRefer: s.onRefer(d)})
}

// onRefer carries out a REFER sent in d, as a peer that takes transfers does: it calls the Refer-To (carrying the
// call's X-Sipbench-Call, so the runner's target files it under the run) and holds that leg until d ends.
func (s *Server) onRefer(d *diago.DialogServerSession) func(*diago.DialogClientSession) error {
	return func(leg *diago.DialogClientSession) error {
		var hs []sip.Header
		if h := d.InviteRequest.GetHeader(uas.BenchCallHeader); h != nil {
			hs = append(hs, sip.NewHeader(uas.BenchCallHeader, h.Value()))
		}
		if _, err := leg.Invite(d.Context(), diago.InviteClientOptions{Headers: hs}); err != nil {
			return err
		}
		if err := leg.Ack(d.Context()); err != nil {
			return err
		}
		select {
		case <-d.Context().Done():
		case <-leg.Context().Done():
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return uas.HangupClient(ctx, leg)
	}
}

// ReferMiddleware records each REFER, and answers it where its call's route says how (Route.Refer) or doesn't take
// its Refer-To (Require.ReferTo), before diago accepts it. Pass it to diago.WithServerRequestMiddleware.
func (s *Server) ReferMiddleware(next sipgo.RequestHandler) sipgo.RequestHandler {
	return func(req *sip.Request, tx sip.ServerTransaction) {
		if req.Method == sip.REFER {
			id, _ := sip.DialogIDFromRequestUAS(req)
			s.mu.RLock()
			c := s.up[id]
			s.mu.RUnlock()
			s.store.AddRefer(id, req)
			if c.route.Refer != nil {
				c.route.Refer.answer(c.d, req, tx, s.store, s.log)
				return
			}
			r := c.route.Require
			var to sip.Uri
			ps := sip.NewParams()
			if h := req.GetHeader("Refer-To"); h != nil {
				if _, err := sip.ParseAddressValue(h.Value(), &to, &ps); err == nil {
					if code, reason := r.refuseRefer(to); code != 0 {
						s.log.Info("REFER refused", "call", id, "referTo", to.String(), "code", code)
						_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
						return
					}
					if r != nil && r.ReferVia != "" {
						if host, port, err := net.SplitHostPort(r.ReferVia); err == nil {
							if p, err := strconv.Atoi(port); err == nil {
								to.Host, to.Port = host, p
								req.ReplaceHeader(sip.NewHeader("Refer-To", "<"+to.String()+">"))
							}
						}
					}
				}
			}
		}
		next(req, tx)
	}
}

// Handler is the control API:
//
//	GET  /healthz              200 when serving
//	GET  /calls[?benchCall=id] call records, oldest first
//	GET  /bindings[?run=id]    the registrars' current bindings, by user
//	POST /runs/{run}/routes    add or replace routes for one run's calls only (see uas.RunOf)
//	DELETE /runs/{run}         forget one run's calls and routes
//	POST /reset                forget every call and run, and return to the starting config
//	GET  /config               the current config
//	PUT  /config               replace the config (YAML or JSON body)
//	POST /routes               add or replace routes for every run (YAML or JSON map of name to route)
//
// A runner keeps to its own run, so several can share the mock; /reset and the config endpoints are for tests and
// operators.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /calls", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.store.Calls(r.URL.Query().Get("benchCall")))
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, _ *http.Request) {
		s.store.Reset()
		s.mu.Lock()
		s.cfg = s.initial.clone()
		s.runs = map[string]map[string]Route{}
		s.bindings = map[string]map[string][]binding{}
		s.challenged = map[string]int{}
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /runs/{run}/routes", func(w http.ResponseWriter, r *http.Request) {
		routes, err := readRoutes(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Check them as a config would, against the config's routes so a default route still resolves.
		check := s.config().clone()
		maps.Copy(check.Routes, routes)
		if err := check.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		run := r.PathValue("run")
		s.mu.Lock()
		if s.runs[run] == nil {
			s.runs[run] = map[string]Route{}
		}
		maps.Copy(s.runs[run], routes)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		run := r.PathValue("run")
		s.store.DeleteRun(run)
		s.mu.Lock()
		delete(s.runs, run)
		delete(s.bindings, run)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// The contacts registered now for each registrar user, for the run named by ?run= (none: requests without a
	// run header).
	mux.HandleFunc("GET /bindings", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		out := map[string][]string{}
		s.mu.RLock()
		for user, bs := range s.bindings[r.URL.Query().Get("run")] {
			for _, b := range bs {
				if b.expires.After(now) {
					out[user] = append(out[user], b.contact.String())
				}
			}
		}
		s.mu.RUnlock()
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, s.config())
	})
	mux.HandleFunc("PUT /config", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c, err := ParseConfig(b)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.cfg = c
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /routes", func(w http.ResponseWriter, r *http.Request) {
		routes, err := readRoutes(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		next := s.cfg.clone()
		maps.Copy(next.Routes, routes)
		if err := next.Validate(); err != nil {
			s.mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.cfg = next
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func readRoutes(r *http.Request) (map[string]Route, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var routes map[string]Route
	if err := yaml.Unmarshal(b, &routes); err != nil {
		return nil, err
	}
	return routes, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
