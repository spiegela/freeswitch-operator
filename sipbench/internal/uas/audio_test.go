package uas

import "testing"

func TestAudioProfiles(t *testing.T) {
	for sdp, want := range map[string]string{
		"": "",
		"v=0\r\nm=audio 4000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n":                                               "RTP/AVP",
		"m=audio 4000 RTP/SAVP 0\r\na=crypto:1 A inline:x\r\na=crypto:2 B inline:y\r\nm=audio 4000 RTP/AVP 0\r\n": "RTP/SAVP+keys RTP/AVP",
		"m=audio 0 RTP/SAVP 0\r\na=crypto:1 A inline:x\r\nm=audio 4000 RTP/AVP 0\r\n":                             "RTP/AVP",
		"m=audio 4000 RTP/AVP 0\r\nm=video 4002 RTP/SAVP 96\r\na=crypto:1 A inline:x\r\n":                         "RTP/AVP",
	} {
		if got := AudioProfiles([]byte(sdp)); got != want {
			t.Errorf("%q: got %q, want %q", sdp, got, want)
		}
	}
}
