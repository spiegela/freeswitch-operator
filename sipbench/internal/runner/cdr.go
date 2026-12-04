package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// conversationHeader carries the conversation id the runner gives each call it checks the record of; the call
// tracer keeps it (-cdr-conversation-header).
const conversationHeader = "X-Conversation-ID"

// CDR is what the call tracer's record of a call said (docs/cdr.schema.json, the fields the runner checks).
type CDR struct {
	TraceID        string `json:"trace_id"`
	ConversationID string `json:"conversation_id"`
	Outcome        string `json:"outcome"`
	Hangup         string `json:"hangup,omitempty"`
	SIPStatus      int    `json:"sip_status,omitempty"`
	SetupMs        *int64 `json:"setup_ms,omitempty"`
	TalkMs         *int64 `json:"talk_ms,omitempty"`
	Legs           []struct {
		CallID    string `json:"call_id"`
		SIPStatus int    `json:"sip_status,omitempty"`
	} `json:"legs"`
	Complete bool `json:"complete"`
}

// startCDR connects to the call tracer's CDR database, with Config.CDRDSN.
func (r *Runner) startCDR(ctx context.Context) error {
	if r.cfg.CDRDSN == "" {
		return nil
	}
	pool, err := pgxpool.New(ctx, r.cfg.CDRDSN)
	if err != nil {
		return fmt.Errorf("CDR database: %w", err)
	}
	r.cdr = pool
	context.AfterFunc(ctx, pool.Close)
	return nil
}

// waitCDR looks the call's record up by its conversation id, as a backend would, until it is written or traceWait
// passes: the tracer writes it as it closes the call, after its grace.
func (r *Runner) waitCDR(ctx context.Context, conversation string) (*CDR, error) {
	ctx, cancel := context.WithTimeout(ctx, traceWait)
	defer cancel()
	for {
		var raw []byte
		err := r.cdr.QueryRow(ctx, `SELECT record FROM cdr WHERE conversation_id = $1`, conversation).Scan(&raw)
		switch {
		case err == nil:
			var c CDR
			return &c, json.Unmarshal(raw, &c)
		case !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// cdrCheck compares a call's record with what the scenario expects of it.
func cdrCheck(got *CDR, x scenario.CDRExpect) []string {
	if got == nil {
		return []string{"cdr: no record with the call's conversation id"}
	}
	var fs []string
	add := func(format string, a ...any) { fs = append(fs, "cdr: "+fmt.Sprintf(format, a...)) }
	if got.Outcome != x.Outcome {
		add("outcome %q, want %q", got.Outcome, x.Outcome)
	}
	if got.Hangup != x.Hangup {
		add("hangup %q, want %q", got.Hangup, x.Hangup)
	}
	if x.SIPStatus != 0 && got.SIPStatus != x.SIPStatus {
		add("sip_status %d, want %d", got.SIPStatus, x.SIPStatus)
	}
	legs := make([]int, len(got.Legs))
	for i, l := range got.Legs {
		legs[i] = l.SIPStatus
	}
	if len(x.Legs) > 0 && !slices.Equal(legs, x.Legs) {
		add("legs' statuses %v, want %v", legs, x.Legs)
	}
	if got.Complete == x.Incomplete {
		add("complete %v, want %v", got.Complete, !x.Incomplete)
	}
	if (got.TalkMs != nil) != x.Talked {
		add("has a talk time %v, want %v", got.TalkMs != nil, x.Talked)
	}
	if x.MinSetupMs > 0 && (got.SetupMs == nil || *got.SetupMs < int64(x.MinSetupMs)) {
		setup := "none"
		if got.SetupMs != nil {
			setup = fmt.Sprintf("%d ms", *got.SetupMs)
		}
		add("setup time %s, want at least %d ms", setup, x.MinSetupMs)
	}
	return fs
}
