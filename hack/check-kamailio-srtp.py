"""The node and the Peers of hack/check-kamailio-srtp.sh, on plain sockets, one address each."""
import re, select, socket, sys, time, urllib.request

KAM, PORT, METRICS = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
NET = "172.30.55."
IPS = {"node": NET + "31", "required": NET + "41", "optional": NET + "42", "none": NET + "43"}
SOCK = {}
for name, ip in IPS.items():
    SOCK[name] = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    SOCK[name].bind((ip, 5060))
KEY = "a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:WVNfX19zZW1jdGwgKCkgewkyMjA7fQp9CnVubGVz\r\n"
HEAD = "v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=x\r\nc=IN IP4 192.0.2.1\r\nt=0 0\r\n"


def m(proto, keys="", port=4000, kind="audio"):
    return "m=%s %d %s 0\r\na=rtpmap:0 PCMU/8000\r\n%s" % (kind, port, proto, keys)


SAVP, AVP, AVPKEYS = m("RTP/SAVP", KEY), m("RTP/AVP"), m("RTP/AVP", KEY)
BOTH = SAVP + AVP  # what FreeSWITCH offers
ODD = m("RTP/SAVP", KEY.replace("AES_CM_128", "F8_128"))
FAX = m("udptl", kind="image")


def shape(msg):
    """The SDP in short: each section's profile, +keys, and /0 for port 0."""
    if "\r\n\r\nv=0" not in msg:
        return ""
    return " ".join(re.sub("RTP/", "", s.split(" ")[2]) + ("+keys" if "a=crypto" in s else "") + ("/0" if s.split(" ")[1] == "0" else "")
                    for s in re.split(r"(?m)^(?=m=)", msg)[1:])


def heads(msg, *names):
    return "".join(l + "\r\n" for l in msg.split("\r\n\r\n")[0].split("\r\n")[1:] if l.split(":")[0].lower() in names)


def send(who, msg, sdp):
    body = HEAD + sdp if sdp else ""
    SOCK[who].sendto((msg + ("Content-Type: application/sdp\r\n" if body else "") + "Content-Length: %d\r\n\r\n%s" % (len(body), body)).encode(), (KAM, PORT))


def get(who, want, cid, wait=1.0):
    """The next message to who, of this call, that want matches. Anything else is dropped."""
    end = time.time() + wait
    while time.time() < end:
        if select.select([SOCK[who]], [], [], max(0, end - time.time()))[0]:
            msg = SOCK[who].recv(65535).decode()
            if cid in msg and re.match(want, msg):
                return msg
    return ""


count = 0


class Call:
    def __init__(self, frm, to, user, offer, answer, status="200 OK"):
        """frm calls user, and to answers. offered and answered are what reached the other side; code is frm's reply."""
        global count
        count += 1
        self.id, self.a, self.b, self.cseq = "srtp-%d" % count, frm, to, 1
        self.offered = self.answered = self.code = ""
        send(frm, "INVITE sip:%s@%s SIP/2.0\r\nVia: SIP/2.0/UDP %s:5060;branch=z9hG4bK%s\r\nMax-Forwards: 70\r\n"
             "From: <sip:+15550100@%s>;tag=a\r\nTo: <sip:%s@%s>\r\nCall-ID: %s\r\nCSeq: 1 INVITE\r\nContact: <sip:a@%s:5060>\r\n" % (
                 user, KAM, IPS[frm], self.id, IPS[frm], user, KAM, self.id, IPS[frm]), offer)
        req = get(to, "INVITE", self.id) if to else ""
        if req:
            self.req, self.offered = req, shape(req)
            self.reply(to, req, status, answer)
        res = get(frm, r"SIP/2.0 [2-6]", self.id)
        self.code, self.answered, self.res = res[8:11], shape(res), res
        if self.code == "200":
            self.within(frm, "ACK", "")

    def reply(self, who, req, status, sdp):
        to = heads(req, "to").rstrip()
        send(who, "SIP/2.0 %s\r\n" % status + heads(req, "via", "from", "call-id", "cseq", "record-route") + to +
             ("" if ";tag=" in to else ";tag=b") + "\r\nContact: <sip:b@%s:5060>\r\n" % IPS[who], sdp)

    def within(self, who, method, sdp):
        """A request in the dialog, from either side."""
        rr = re.findall(r"(?mi)^Record-Route: (.*)\r$", self.res)
        f, t = heads(self.res, "from"), heads(self.res, "to")
        if who != self.a:
            f, t, rr = t.replace("To:", "From:"), f.replace("From:", "To:"), rr[::-1]
        self.cseq += method != "ACK"
        other = self.b if who == self.a else self.a
        send(who, "%s sip:x@%s:5060 SIP/2.0\r\nVia: SIP/2.0/UDP %s:5060;branch=z9hG4bK%s%s%d\r\nMax-Forwards: 70\r\n" % (
            method, IPS[other], IPS[who], self.id, method, self.cseq) + "".join("Route: %s\r\n" % r for r in rr[::-1]) + f + t +
            "Call-ID: %s\r\nCSeq: %d %s\r\nContact: <sip:x@%s:5060>\r\n" % (self.id, self.cseq, method, IPS[who]), sdp)
        if method == "ACK":
            get(other, "ACK", self.id, 0.5)
        return other

    def reinvite(self, who, offer, answer):
        other = self.within(who, "INVITE", offer)
        req = get(other, "INVITE", self.id, 0.6)
        if req:
            self.reply(other, req, "200 OK", answer)
        res = get(who, r"SIP/2.0 [2-6]", self.id)
        return res[8:11], shape(req), shape(res)


failed = 0


def check(name, got, want):
    global failed
    failed += got != want
    print("%s  %-46s %s%s" % ("ok  " if got == want else "FAIL", name, got, "" if got == want else "  want %s" % (want,)))


def call(name, frm, to, user, offer, answer, want, **kw):
    c = Call(frm, to, user, offer, answer, **kw)
    check(name, (c.code, c.offered, c.answered), want)
    return c


IN = "+15550199"
TO = {"required": "+15510000", "optional": "+15520000", "none": "+15530000"}

# From a Peer: (code, what the node was offered, what the Peer was answered).
req = call("required offers SRTP", "required", "node", IN, SAVP, SAVP, ("200", "SAVP+keys", "SAVP+keys"))
call("required offers plain", "required", None, IN, AVP, "", ("488", "", ""))
call("required offers keys as AVP", "required", None, IN, AVPKEYS, "", ("488", "", ""))
call("required offers both", "required", None, IN, BOTH, "", ("488", "", ""))
call("required offers SAVP without keys", "required", None, IN, m("RTP/SAVP"), "", ("488", "", ""))
call("required offers another suite", "required", None, IN, ODD, "", ("488", "", ""))
call("required: keys in a video section alone", "required", None, IN, m("RTP/SAVP") + m("RTP/SAVP", KEY, kind="video"), "", ("488", "", ""))
call("optional offers SRTP", "optional", "node", IN, SAVP, SAVP, ("200", "SAVP+keys", "SAVP+keys"))
call("optional offers keys as AVP", "optional", "node", IN, AVPKEYS, SAVP, ("200", "SAVP+keys", "AVP+keys"))
opt = call("optional offers plain", "optional", "node", IN, AVP, AVP, ("200", "AVP", "AVP"))
call("optional offers another suite", "optional", None, IN, ODD, "", ("488", "", ""))
call("none offers plain", "none", "node", IN, AVP, AVP, ("200", "AVP", "AVP"))
call("none offers SRTP", "none", "node", IN, SAVP, SAVP, ("200", "SAVP+keys", "SAVP+keys"))
call("no offer: the node's is shaped", "optional", "node", IN, "", BOTH, ("200", "", "AVP+keys"))

# To a Peer: (code, what the Peer was offered, what the node was answered).
out = call("to required", "node", "required", TO["required"], BOTH, SAVP, ("200", "SAVP+keys", "SAVP+keys"))
call("to required, answered keys as AVP", "node", "required", TO["required"], BOTH, AVPKEYS, ("200", "SAVP+keys", "SAVP+keys"))
call("to required, answered plain", "node", "required", TO["required"], BOTH, AVP, ("200", "SAVP+keys", "AVP/0"))
call("to required, plain offer", "node", None, TO["required"], AVP, "", ("488", "", ""))
call("to optional, answered with keys", "node", "optional", TO["optional"], BOTH, AVPKEYS, ("200", "AVP+keys", "SAVP+keys"))
call("to optional, answered plain", "node", "optional", TO["optional"], BOTH, AVP, ("200", "AVP+keys", "AVP"))
call("to none", "node", "none", TO["none"], BOTH, AVP, ("200", "AVP", "AVP"))

# A rule's Peers, required then none: the second gets its own shape, not the first's.
c = Call("node", "required", "+15540000", BOTH, "", status="503 Service Unavailable")
check("failover from required to none", (c.offered, shape(get("none", "INVITE", c.id))), ("SAVP+keys", "AVP"))

# In a call: (code, what the other side was offered, what came back).
check("re-INVITE from required, SRTP", req.reinvite("required", SAVP, SAVP), ("200", "SAVP+keys", "SAVP+keys"))
check("re-INVITE from required, plain", req.reinvite("required", AVP, AVP), ("488", "", ""))
check("re-INVITE from required, fax", req.reinvite("required", FAX, FAX), ("488", "", ""))
check("re-INVITE to required, SRTP", req.reinvite("node", SAVP, SAVP), ("200", "SAVP+keys", "SAVP+keys"))
check("re-INVITE to required, plain", out.reinvite("node", AVP, AVP), ("488", "", ""))
check("re-INVITE to required, answered plain", out.reinvite("node", SAVP, AVP), ("200", "SAVP+keys", "AVP/0"))
check("re-INVITE from optional, keys as AVP", opt.reinvite("optional", AVPKEYS, SAVP), ("200", "SAVP+keys", "AVP+keys"))

metrics = urllib.request.urlopen("http://%s:%d/metrics" % (KAM, METRICS)).read().decode()
seen = {k: int(float(v)) for k, v in re.findall(r'^kamailio_(?:media_calls|rejected_requests)_total\{(.*?)\} (\S+)', metrics, re.M)}
for labels, want in (('peer="required", media="srtp"', 3), ('peer="required", media="rtp"', 0), ('peer="optional", media="srtp"', 4),
                     ('peer="optional", media="rtp"', 2), ('peer="none", media="srtp"', 1), ('peer="none", media="rtp"', 2),
                     ('reason="srtp_required"', 10), ('reason="srtp_suite"', 1)):
    check("counted " + labels, seen.get(labels, 0), want)
sys.exit(1 if failed else 0)
