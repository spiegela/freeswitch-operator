package uas

import "strings"

// AudioProfiles is the RTP profile of each audio section in an SDP, with "+keys" when the section has SRTP keys
// (a=crypto), as "RTP/SAVP+keys RTP/AVP". A section with port 0 isn't one. Empty without an SDP.
func AudioProfiles(sdp []byte) string {
	var out []string
	audio := false
	for l := range strings.Lines(string(sdp)) {
		f := strings.Fields(l)
		switch {
		case strings.HasPrefix(l, "m="):
			if audio = strings.HasPrefix(l, "m=audio") && len(f) > 2 && f[1] != "0"; audio {
				out = append(out, f[2])
			}
		case audio && strings.HasPrefix(l, "a=crypto:") && !strings.HasSuffix(out[len(out)-1], "+keys"):
			out[len(out)-1] += "+keys"
		}
	}
	return strings.Join(out, " ")
}
