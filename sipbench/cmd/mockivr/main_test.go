package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Each request is answered from what it carries alone, as when every one reaches a different replica.
func TestNext(t *testing.T) {
	for name, tc := range map[string]struct {
		post url.Values
		want string
	}{
		"new call": {url.Values{"variable_edge_outbound": {"10.0.0.1:5060"}},
			`<params><step>digits</step><outbound>10.0.0.1:5060</outbound></params>`},
		"right keys": {url.Values{"step": {"digits"}, "outbound": {"10.0.0.1:5060"}, "ivr_digits": {"1234"}},
			`<execute application="bridge" data="sofia/trunks/target@10.0.0.1:5060"></execute>`},
		"wrong keys":  {url.Values{"step": {"digits"}, "ivr_digits": {"9999"}}, `<work><hangup></hangup></work>`},
		"no keys":     {url.Values{"step": {"digits"}}, `<work><hangup></hangup></work>`},
		"transferred": {url.Values{"step": {"digits", "done"}, "ivr_digits": {"1234"}}, `<work><hangup></hangup></work>`},
		"call ended":  {url.Values{"step": {"digits"}, "ivr_digits": {"1234"}, "exiting": {"true"}}, `<work></work>`},
	} {
		r := httptest.NewRequest(http.MethodPost, "/ivr", strings.NewReader(tc.post.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		next(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want %s", name, w.Code, w.Body, tc.want)
		}
	}
}
