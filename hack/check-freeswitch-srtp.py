"""The far end of hack/check-freeswitch-srtp.sh: Kamailio (5060) and the backend (5070) in one, on plain sockets.

An SRTP packet of G.711 is 182 bytes (a 10-byte tag) where RTP's is 172, which tells the two apart without keys.
"""
import base64, os, re, select, socket, struct, sys, time

FS, ME, WORK = sys.argv[1:4]
SUITE = "AES_CM_128_HMAC_SHA1_80"


def udp(port):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((ME, port))
    return s


SIP = {"peer": udp(5060), "backend": udp(5070)}
RTP = {"caller": udp(20000), "backend": udp(20002), "callee": udp(20004)}


def key():
    return "a=crypto:1 %s inline:%s\r\n" % (SUITE, base64.b64encode(os.urandom(30)).decode())


def sdp(leg, proto="RTP/AVP", crypto=False):
    return ("v=0\r\no=- 1 1 IN IP4 {0}\r\ns=-\r\nc=IN IP4 {0}\r\nt=0 0\r\nm=audio {1} {2} 0 101\r\n"
            "a=rtpmap:0 PCMU/8000\r\na=rtpmap:101 telephone-event/8000\r\n{3}").format(
        ME, RTP[leg].getsockname()[1], proto, key() if crypto else "")


def header(msg, name):
    return "".join(re.findall(r"(?mi)^%s:.*\r\n" % name, msg))


def media(msg):
    m = re.search(r"m=audio (\d+) (\S+)", msg)
    keys = re.findall(r"a=crypto:\d+ (\S+) inline:(\S+)", msg)
    return {"port": int(m[1]), "proto": m[2], "keys": keys} if m else None


def sections(msg):
    """Each audio section's profile, and its keys."""
    return [(s.split(" ")[2], re.findall(r"inline:(\S+)", s)) for s in re.split(r"(?m)^(?=m=)", msg)[1:]]


class Call:
    """One call into FreeSWITCH: offer is the caller's SDP, answers what the leg out of FreeSWITCH is answered with."""

    def __init__(self, offer, answer, headers=""):
        self.id = os.urandom(8).hex()
        self.offer, self.answer = offer, answer
        self.final = self.out = self.reinvite = None
        self.at, self.seen, self.offered, self.port0 = {}, {}, [], False
        body = offer or ""
        self.send("peer", "INVITE sip:100@{f} SIP/2.0\r\nVia: SIP/2.0/UDP {m}:5060;branch=z9hG4bK{i}\r\n"
                  "Max-Forwards: 70\r\nFrom: <sip:caller@{m}>;tag=c\r\nTo: <sip:100@{f}>\r\nCall-ID: {i}\r\n"
                  "CSeq: 1 INVITE\r\nContact: <sip:caller@{m}:5060>\r\n{h}{t}Content-Length: {n}\r\n\r\n{b}".format(
                      f=FS, m=ME, i=self.id, h=headers, n=len(body), b=body,
                      t="Content-Type: application/sdp\r\n" if body else ""))

    def send(self, sock, msg):
        SIP[sock].sendto(msg.encode(), (FS, self.port(sock)))

    def port(self, sock):
        return 5060 if sock == "peer" else 5080

    def reply(self, sock, req, src, status, body=""):
        to = header(req, "To")
        if ";tag=" not in to:
            to = to.rstrip() + ";tag=%s\r\n" % sock
        msg = ("SIP/2.0 %s\r\n" % status + header(req, "Via") + header(req, "From") + to + header(req, "Call-ID") +
               header(req, "CSeq") + "Contact: <sip:x@%s:%d>\r\n" % (ME, SIP[sock].getsockname()[1]) +
               ("Content-Type: application/sdp\r\n" if body else "") + "Content-Length: %d\r\n\r\n%s" % (len(body), body))
        SIP[sock].sendto(msg.encode(), src)

    def run(self, seconds, until=lambda c: False):
        end, tick, seq = time.time() + seconds, 0, 0
        while time.time() < end and not until(self):
            r, _, _ = select.select([*SIP.values(), *RTP.values()], [], [], 0.02)
            for s in r:
                data, src = s.recvfrom(4096)
                for leg, sock in RTP.items():
                    if s is sock and len(data) > 100:
                        self.seen[leg] = (len(data), struct.unpack("!I", data[8:12])[0])
                for leg, sock in SIP.items():
                    if s is sock:
                        self.sip(leg, data.decode(), src)
            if time.time() - tick >= 0.02:
                tick, seq = time.time(), (seq + 1) & 0xFFFF
                for leg, port in self.at.items():  # plain RTP: only plain legs need to hear something
                    if not port:
                        continue
                    RTP[leg].sendto(struct.pack("!BBHII", 0x80, 0, seq, seq * 160, hash(leg) & 0xFFFFFFFF) +
                                    b"\xff" * 160, (FS, port))
        return self

    def sip(self, sock, msg, src):
        if msg.startswith("SIP/2.0"):
            if sock == "peer" and self.id in msg and msg[8] in "23456" and "1 INVITE" in msg:
                self.final = msg
                m = media(msg)
                if msg[8] == "2" and m:
                    if not m["keys"]:
                        self.at["caller"] = m["port"]
                    body = "" if self.offer else sdp("caller", m["proto"], bool(m["keys"]))
                    self.send("peer", "ACK sip:100@%s SIP/2.0\r\nVia: SIP/2.0/UDP %s:5060;branch=z9hG4bKa%s\r\n" % (
                        FS, ME, self.id) + header(msg, "From") + header(msg, "To") + header(msg, "Call-ID") +
                        "CSeq: 1 ACK\r\n" + ("Content-Type: application/sdp\r\n" if body else "") +
                        "Content-Length: %d\r\n\r\n%s" % (len(body), body))
            return
        method = msg.split(" ")[0]
        if method == "INVITE":
            tagged = ";tag=" in header(msg, "To")
            leg = "backend" if sock == "backend" else "caller" if self.id in msg else "callee"
            m = media(msg)
            if tagged:
                self.reinvite = self.reinvite or {}
                self.reinvite[leg] = m
                print("      recovery re-INVITE to %s: %s" % (leg, [(p, len(k)) for p, k in sections(msg)]))
                proto, crypto = m["proto"], bool(m["keys"])
            else:
                if leg == "caller":
                    return
                self.out = m
                self.offered = sections(msg)
                proto, crypto = self.answer
            if not (m["keys"] and crypto):
                self.at[leg] = m["port"]
            body = sdp(leg, proto, crypto)
            if self.port0:
                body = re.sub(r"m=audio \d+", "m=audio 0", body)
            self.reply(sock, msg, src, "200 OK", body)
        elif method != "ACK":
            self.reply(sock, msg, src, "200 OK")

    def hangup(self):
        if self.final and self.final[8] == "2":
            self.send("peer", "BYE sip:100@%s SIP/2.0\r\nVia: SIP/2.0/UDP %s:5060;branch=z9hG4bKb%s\r\n" % (
                FS, ME, self.id) + header(self.final, "From") + header(self.final, "To") +
                header(self.final, "Call-ID") + "CSeq: 9 BYE\r\nContent-Length: 0\r\n\r\n")
        self.run(0.5)


failed = 0


def check(name, ok, detail):
    global failed
    failed += not ok
    print("%s  %-34s %s" % ("ok  " if ok else "FAIL", name, detail), flush=True)


def show(m):
    return "none" if not m else "%s port=%d keys=%s" % (m["proto"], m["port"], [k[0] for k in m["keys"]])


def status(c):
    return c.final.split("\r\n")[0] if c.final else "no answer"


SRTP, PLAIN = 182, 172
up = ("RTP/AVP", False)

for name, offer, want in (
    ("in: SAVP offer", sdp("caller", "RTP/SAVP", True), ("RTP/SAVP", SRTP)),
    ("in: plain offer", sdp("caller"), ("RTP/AVP", PLAIN)),
):
    c = Call(offer, up).run(1.5)
    m = media(c.final or "")
    size = c.seen.get("caller", (0,))[0]
    check(name, bool(m) and m["proto"] == want[0] and size == want[1] and bool(m["keys"]) == (want[1] == SRTP),
          "%s; %s; caller hears %d-byte packets; backend offered %s" % (status(c), show(m), size, show(c.out)))
    check(name + ", backend leg", c.out is not None and not c.out["keys"], show(c.out))
    c.hangup()

# FreeSWITCH refuses keys with plain RTP's profile, each way: Kamailio writes them as RTP/SAVP toward it.
c = Call(sdp("caller", "RTP/AVP", True), up).run(1)
check("in: AVP offer with keys refused", (c.final or "")[8:11] == "488", status(c))
c.hangup()

to_peer = "X-Edge-To-Peer: pbx.example\r\n"
for name, answer, want in (
    ("out: answered SAVP with keys", ("RTP/SAVP", True), SRTP),
    ("out: answered plain", ("RTP/AVP", False), PLAIN),
):
    c = Call(sdp("caller"), answer, to_peer).run(1.5)
    size = c.seen.get("callee", (0,))[0]
    check(name, size == want, "%s; offered %s; callee hears %d-byte packets" % (status(c), show(c.out), size))
    c.hangup()

c = Call(sdp("caller"), ("RTP/SAVP", True), to_peer).run(1)
offered = [(m, bool(k)) for m, k in c.offered]
check("out: offers SRTP, then plain", offered == [("RTP/SAVP", True), ("RTP/AVP", False)], str(offered))
c.hangup()
# What Kamailio makes of a plain answer from a Peer that must use SRTP: port 0, and the call ends.
c = Call(sdp("caller"), ("RTP/AVP", False), to_peer)
c.port0 = True
c.run(1.5)
check("out: answered with port 0 ends the call", (c.final or "")[8] in "456" and not c.seen.get("callee"), status(c))
c.hangup()

# Recovery, last: the shell kills FreeSWITCH, starts it on the same database and runs `sofia recover`.
offer = sdp("caller", "RTP/SAVP", True)
c = Call(offer, up).run(1.5)
if not media(c.final or ""):
    sys.exit("no SRTP call to recover")
before, old = media(c.final or ""), c.seen.get("caller")
c.seen = {}
open(WORK + "/recover", "w").close()
c.run(40, lambda c: (c.reinvite or {}).get("caller") and time.time() and c.seen.get("caller"))
c.run(1)
after, new = (c.reinvite or {}).get("caller"), c.seen.get("caller")
print("      recovery: keys %s -> %s; packets %s -> %s" % (
    before and before["keys"], after and after["keys"], old, new))
check("recover: SRTP offered again", bool(after and after["keys"]), show(after))
check("recover: SRTP heard again", bool(new) and new[0] == SRTP, str(new))
rekeyed = bool(before and after and after["keys"] and before["keys"][0] != after["keys"][0])
check("recover: new key or new SSRC", rekeyed or bool(old and new and old[1] != new[1]),
      "key %s, SSRC %s" % ("new" if rekeyed else "kept", "new" if old and new and old[1] != new[1] else "kept"))
sys.exit(1 if failed else 0)
