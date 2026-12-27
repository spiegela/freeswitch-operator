# The peers and the nodes for hack/check-kamailio-outbound.sh. Serving (no arguments), it prints each request it gets
# (then "--") and answers an INVITE by its Request-URI user: ...0503 gets 503, ...0404 gets 404, ...0180 rings for
# ever (180, no final answer), ...0200 is answered (200), support-agent gets 407 until it carries Proxy-Authorization, anything else 180 then 486;
# each failure with a Q.850 Reason. A CANCEL gets 200 and its INVITE 487; anything else gets 200. "send <host>"
# sends the message on stdin (headers, a blank line and any body; Content-Length is added) there from port 5098, and
# prints each reply for 2 s (then "--").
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
    if method == "CANCEL":
        # 200 for the CANCEL, then 487 for the INVITE it ends.
        sock.sendto(reply(req, 200, "OK").encode(), addr)
        sock.sendto(reply(req.replace(" CANCEL\r\n", " INVITE\r\n"), 487, "Request Terminated").encode(), addr)
        continue
    if method != "INVITE":
        sock.sendto(reply(req, 200, "OK").encode(), addr)
        continue
    user = req.split(" ", 2)[1].split(":", 1)[1].split("@", 1)[0]
    head = req.split("\r\n\r\n", 1)[0].lower()
    if user.endswith("0503"):
        sock.sendto(reply(req, 503, "Service Unavailable", "Reason: Q.850;cause=34\r\n").encode(), addr)
    elif user.endswith("0404"):
        sock.sendto(reply(req, 404, "Not Found", 'Reason: Q.850;cause=1;text="Unallocated"\r\n').encode(), addr)
    elif user.endswith("0180"):
        sock.sendto(reply(req, 180, "Ringing").encode(), addr)
    elif user.endswith("0200"):
        sock.sendto(reply(req, 200, "OK", f"Contact: <sip:fs@{req.split(' ', 2)[1].split('@', 1)[1]}>\r\n").encode(), addr)
    elif user == "support-agent" and "proxy-authorization:" not in head:
        sock.sendto(reply(req, 407, "Proxy Authentication Required",
                          'Proxy-Authenticate: Digest realm="ai.test", nonce="n0nce", algorithm=MD5\r\n').encode(), addr)
    else:
        sock.sendto(reply(req, 180, "Ringing").encode(), addr)
        # Apart: Kamailio's UDP workers could take a 486 sent at once before the 180, and drop the 180 as late.
        time.sleep(0.3)
        sock.sendto(reply(req, 486, "Busy Here", "Reason: Q.850;cause=17\r\n").encode(), addr)
