# The peer and the nodes for hack/check-kamailio-behaviour.sh. Serving (no arguments), it prints each request it gets
# (then "--"), and answers like a peer that challenges calls from sbc.example.test (TeamUp's shape) with 407 until
# they carry Proxy-Authorization. A call gets 180 Ringing, with a FreeSWITCH Server header and the headers the edge
# removes toward peers (Organization, Warning, an X-Edge-* one), then 486, or 200 when its Request-URI user ends in
# 77; a REFER gets 202, or 603 when its Refer-To user ends in 0603; anything else gets 200.
# "send <host>" sends the message on stdin (headers, a blank line and any body; Content-Length is added) there from
# port 5098, and prints each reply until none has come for 2 s ($WAIT; then "--").
import os
import re
import socket
import sys
import time

sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
if len(sys.argv) == 3 and sys.argv[1] == "send":
    sock.bind(("0.0.0.0", 5098))
    sock.settimeout(float(os.environ.get("WAIT", "2")))
    head, _, body = sys.stdin.read().replace("\n", "\r\n").partition("\r\n\r\n")
    msg = head + f"\r\nContent-Length: {len(body)}\r\n\r\n" + body
    sock.sendto(msg.encode(), (sys.argv[2], 5060))
    try:
        while True:
            print(sock.recvfrom(65535)[0].decode(errors="replace").replace("\r\n", "\n").rstrip("\n") + "\n--", flush=True)
    except socket.timeout:
        sys.exit(0)
sock.bind(("0.0.0.0", 5060))


def reply(req, code, reason, extra=""):
    keep = [l for l in req.split("\r\n") if l.split(":", 1)[0].lower() in ("via", "from", "to", "call-id", "cseq", "record-route")]
    to = [i for i, l in enumerate(keep) if l.lower().startswith("to:")]
    if code > 100 and to and ";tag=" not in keep[to[0]]:
        keep[to[0]] += ";tag=peer"
    return f"SIP/2.0 {code} {reason}\r\n" + "\r\n".join(keep) + "\r\n" + extra + "Content-Length: 0\r\n\r\n"


while True:
    data, addr = sock.recvfrom(65535)
    req = data.decode(errors="replace")
    method = req.split(" ", 1)[0]
    if method.startswith("SIP/2.0") or method == "ACK":
        continue
    print(req.replace("\r\n", "\n").rstrip("\n") + "\n--", flush=True)
    head = req.split("\r\n\r\n", 1)[0].lower()
    if method == "REFER":
        refused = re.search(r"^refer-to:.*0603@", head, re.M)
        sock.sendto((reply(req, 603, "Decline") if refused else reply(req, 202, "Accepted")).encode(), addr)
        continue
    if method != "INVITE":
        sock.sendto(reply(req, 200, "OK").encode(), addr)
        continue
    if "@sbc.example.test" in head and "proxy-authorization:" not in head:
        sock.sendto(reply(req, 407, "Proxy Authentication Required",
                          'Proxy-Authenticate: Digest realm="teamup.test", nonce="n0nce", algorithm=MD5\r\n').encode(), addr)
        continue
    sock.sendto(reply(req, 180, "Ringing", "Server: FreeSWITCH\r\nOrganization: Peer Inc\r\nWarning: 399 peer \"x\"\r\nX-Edge-Forged: 1\r\n").encode(), addr)
    # Apart: Kamailio's UDP workers could take a 486 sent at once before the 180, and drop the 180 as late.
    time.sleep(0.3)
    if req.split(" ", 2)[1].split("@", 1)[0].endswith("77"):
        contact = f"Contact: <sip:me@{socket.gethostbyname(socket.gethostname())}:5060>\r\n"
        sock.sendto(reply(req, 200, "OK", contact).encode(), addr)
    else:
        sock.sendto(reply(req, 486, "Busy Here").encode(), addr)
