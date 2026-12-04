# The peer and the nodes for hack/check-kamailio-behaviour.sh. Serving (no arguments), it prints each request it gets
# (then "--"), and answers like a peer that challenges calls from sbc.example.test (TeamUp's shape) with 407 until
# they carry Proxy-Authorization. A call gets 180 Ringing, with a FreeSWITCH Server header and the headers the edge
# removes toward peers (Organization, Warning, an X-Edge-* one), then 486; anything else gets 200 (202 a REFER).
# "send <host>" sends the message on stdin (headers, a blank line and any body; Content-Length is added) there from
# port 5098, and prints each reply for 2 s (then "--").
import socket
import sys
import time

sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
if len(sys.argv) == 3 and sys.argv[1] == "send":
    sock.bind(("0.0.0.0", 5098))
    sock.settimeout(2)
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
    keep = [l for l in req.split("\r\n") if l.split(":", 1)[0].lower() in ("via", "from", "to", "call-id", "cseq")]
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
    if method != "INVITE":
        sock.sendto(reply(req, 202 if method == "REFER" else 200, "OK").encode(), addr)
        continue
    if "@sbc.example.test" in head and "proxy-authorization:" not in head:
        sock.sendto(reply(req, 407, "Proxy Authentication Required",
                          'Proxy-Authenticate: Digest realm="teamup.test", nonce="n0nce", algorithm=MD5\r\n').encode(), addr)
        continue
    sock.sendto(reply(req, 180, "Ringing", "Server: FreeSWITCH\r\nOrganization: Peer Inc\r\nWarning: 399 peer \"x\"\r\nX-Edge-Forged: 1\r\n").encode(), addr)
    # Apart: Kamailio's UDP workers could take a 486 sent at once before the 180, and drop the 180 as late.
    time.sleep(0.3)
    sock.sendto(reply(req, 486, "Busy Here").encode(), addr)
