# TLS and SRTP

Design for SIP over TLS (#53) and SRTP toward the peers that require it (#54). They are designed together because
SRTP's keys travel in the SDP, which only TLS keeps private. They will be built as two PRs, TLS first
([below](#how-the-build-splits)). This design builds on [Peers](peers.md), [routes](routes.md) and #51's
[outbound calls](outbound.md) (PR #104, in review), which changed the Peer type, Kamailio's routing and FreeSWITCH's
backend profile. The [open questions](#open-questions) at the end each have a recommended answer, and the ones
already answered are [decided in review](#decided-in-review).

Why now: an enterprise PBX peer that requires both TLS and SRTP is the next trunk to move, and every outside peer
live on the deployment this edge replaces uses TLS with SRTP. #53 and #54 gate moving any of those trunks. Carrier
trunks stay on UDP with plain RTP, and both stay per-peer choices.

## What the edge has to cope with

From the TLS handshakes captured on the deployment this edge replaces (about 86,000 over three weeks):

- **TLS 1.2 everywhere, mostly ECDHE with AES-GCM.** One enterprise peer negotiates only `AES256-SHA`, in both
  directions (RSA key exchange, no forward secrecy).
- **Some clients don't fetch intermediates.** One voice-agent client refused a certificate served without its chain.
- **One PBX pins the issuing root.** It must be told before a renewal that changes the root.
- **Some peers hold one TLS connection for weeks.** Requests to them, a BYE included, must go back over that
  connection, and some send no `;alias` to say so.
- **SRTP is SDES** (keys in the SDP, RFC 4568) on the voice-agent legs and on at least one enterprise SBC. No peer
  uses DTLS-SRTP. Carrier legs are plain RTP.

## Decisions

1. **TLS ends at Kamailio.** Kamailio takes and sends SIP over TLS on the peer side. Toward FreeSWITCH it stays UDP
   on the private network, as today (#53). FreeSWITCH gets no certificates and no TLS profile.
2. **The edge's certificate comes from a `kubernetes.io/tls` Secret.** The operator checks it, copies it to the
   fleet's own Secret, and has Kamailio reload it with no restart ([certificates](#certificates)). When the
   `KamailioCluster` names a cert-manager issuer, the operator creates and owns the `Certificate` that writes that
   Secret, as cert-manager's ingress-shim and gateway-shim do for an Ingress or a Gateway
   ([cert-manager](#cert-manager)). Without an issuer, someone else writes the Secret. The operator doesn't need
   cert-manager to run: it runs without its CRDs.
3. **A Peer's TLS settings are data.** Each Peer on TLS becomes a client profile in Kamailio's `tls.cfg`, rendered and
   reloaded by the table loop like the other tables. Adding or changing a TLS Peer never restarts the fleet.
4. **Requests to a peer go over the connection it opened**, with or without `;alias`
   ([below](#requests-back-over-the-peers-connection)).
5. **SRTP is SDES, set per Peer, and Kamailio decides.** `spec.media.encryption: None | Optional | Required`. Kamailio
   refuses, shapes and flags the SDP for each Peer. FreeSWITCH keeps one fixed setting and gets no per-peer config
   ([SRTP](#srtp)). No DTLS-SRTP.
6. **SRTP needs TLS.** A Peer with `encryption` other than `None` must have `transport: TLS` (CEL). SDES keys sent
   over plain SIP would be readable by anyone on the path.
7. **The issuer is named with cert-manager's standard shim annotations** on the `KamailioCluster`
   (`cert-manager.io/cluster-issuer` and the rest), not a typed field. It is the same convention as Ingress and
   Envoy Gateway ([decided in review](#decided-in-review), question 9). The operator honours a documented subset, and
   names any other `cert-manager.io/*` key it finds rather than ignoring it ([cert-manager](#cert-manager)).
8. **cert-manager is part of the cluster baseline,** installed with the rest of the Kubernetes distribution, never by
   the operator or a scenario. kind installs it with the cluster, so every kind run has it
   ([decided in review](#decided-in-review), question 11).

## Certificates

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: KamailioCluster
metadata:
  name: edge
spec:
  tls:
    port: 5061
    serverName: sbc.example.com               # the name peers are given; in the certificate, Record-Route and Via
    certificateSecretRef: {name: edge-sbc-tls}   # kubernetes.io/tls: tls.crt (leaf, then intermediates), tls.key
```

- **The Secret is the source.** Any `kubernetes.io/tls` Secret in the cluster's namespace will do: one a person
  writes, a `Certificate` of the deployment's own writes, or the operator's `Certificate` writes when an issuer is
  named ([below](#cert-manager)). The CA is the deployment's choice ([question 1](#open-questions)).
- **The operator checks the certificate before any pod sees it.** It parses `tls.crt` and `tls.key` and checks that
  the key matches, that the leaf names `serverName`, that it is in date, and that the chain is complete: every
  certificate after the leaf signs the one before it, and the last one is issued by a root, not by an intermediate
  that's missing. Only a certificate that passes is copied into the fleet's Secret (`<name>-kamailio-credentials`,
  beside the `cred` table), which the pods mount. A bad one sets `CertificateReady=False`, naming the problem, and
  the pods keep the last good one. So an incomplete chain or a wrong name is never served, even by a pod that
  restarts.
- **Rotation drops nothing.** When the Secret changes and passes the checks, the operator writes the new copy. Once
  `reloadDelaySeconds` have passed (the kubelet's time to update the mounted files), it calls `tls.reload` on every
  ready pod over JSON-RPC, and repeats every 10 s until each pod has loaded it, as the table loop does. `tls.reload`
  reads `tls.cfg` and the files it names. New handshakes use the new certificate. Connections already up keep the
  session they negotiated, so a connection that has been up for weeks carries its calls on through the rotation.
- **A changed root or intermediate is announced, not applied silently.** The operator records the chain in status
  (each certificate's subject, issuer, expiry and SHA-256 fingerprint). When a new certificate's chain ends in a
  different root from the one being served, it raises a `Warning` event (`IssuerChanged`). A peer that pins roots has
  to be told before the Secret changes. Renewals from the same CA keep the root, and need no notice.
- **Expiry is watched.** `status.tls.notAfter`, and an alert (`EdgeCertificateExpiresSoon`) at 21 days. cert-manager
  renews a 90-day certificate 30 days before it expires, so a renewal that keeps failing is caught with three weeks
  still left.

`spec.tls` itself (adding TLS, the port, `serverName`) is a listener, so changing it rolls the fleet once, as any
listener does ([what restarts](kamailio.md#what-restarts)). A new certificate is a reload, and so is a change to
the issuer annotations or `dnsNames`, which reaches Kamailio only as a new certificate.

### cert-manager

cert-manager's ingress-shim and gateway-shim create a `Certificate` for an Ingress or Gateway that names an issuer
in its annotations. They don't watch custom resources, so for a `KamailioCluster` the operator plays that part
itself, with the same annotations:

```yaml
kind: KamailioCluster
metadata:
  name: edge
  annotations:
    cert-manager.io/cluster-issuer: public-ca
    cert-manager.io/duration: 2160h
    cert-manager.io/renew-before: 720h
spec:
  tls:
    port: 5061
    serverName: sbc.example.com
    dnsNames: [sbc-east.example.com]          # optional: names besides serverName
    certificateSecretRef: {name: edge-sbc-tls}   # optional with an issuer: default <name>-kamailio-tls
```

The annotations the operator honours, each as cert-manager's shims read it:

| Annotation | Sets on the `Certificate` | Checked |
| --- | --- | --- |
| `cert-manager.io/issuer` | `issuerRef.name`, kind `Issuer` (in the cluster's namespace) | a DNS subdomain; not together with `cluster-issuer` |
| `cert-manager.io/cluster-issuer` | `issuerRef.name`, kind `ClusterIssuer` | a DNS subdomain; not together with `issuer` |
| `cert-manager.io/issuer-kind` | `issuerRef.kind`, for an external issuer (with `issuer`) | a Kind name; needs `issuer` |
| `cert-manager.io/issuer-group` | `issuerRef.group`, for an external issuer (default `cert-manager.io`) | a DNS subdomain; needs `issuer` |
| `cert-manager.io/duration` | `duration` | a Go duration of at least 1 h |
| `cert-manager.io/renew-before` | `renewBefore` | a Go duration shorter than the duration (90 days when `duration` isn't set) |
| `cert-manager.io/common-name` | `commonName` | at most 64 characters, and one of the certificate's names |

The certificate's names come from the spec, as an Ingress's come from its `tls.hosts`: `serverName`, then
`dnsNames`. That's why there is no annotation for them.

- **Any other `cert-manager.io/*` key is named, not ignored.** That covers a misspelling
  (`cert-manager.io/cluster-isuer`) and the shims' keys the operator doesn't support: `subject-*`, `usages`,
  `private-key-*` (the key is fixed, below), `email-sans`, `ip-sans`, `uri-sans`, `revision-history-limit` and
  `issue-temporary-certificate`. Each sets `CertificateAnnotations=False` (reason `UnsupportedAnnotation`) with a
  `Warning` event, naming the keys. A `Certificate` is still made from the keys the operator does honour. If none of
  them names an issuer (a misspelt issuer key), no `Certificate` is made, and the condition says why.
- **A value that fails its check** sets `CertificateReady=False` (reason `InvalidAnnotation`), naming the key and
  value, with a `Warning` event. The operator then leaves its `Certificate` as it was, so a working one keeps renewing
  while the annotation is fixed.
- **Annotations aren't spec,** so a change to them doesn't bump the cluster's generation. The controller's predicate
  lets annotation changes through as well as generation changes. CEL can't check annotations, so the controller does.
- **cert-manager's own shims never act on a `KamailioCluster`,** so there is only ever one `Certificate` maker.

- **With an issuer annotation, the operator creates and owns a `Certificate`** named `<name>-kamailio-tls`, in the
  cluster's namespace. Its `dnsNames` are `serverName` and then `dnsNames`. Its `secretName` is
  `certificateSecretRef.name`, the Secret the edge already reads. It also carries the issuer, duration, renew-before
  and common name from the annotations, an RSA 2048 private key that rotates on every renewal
  (`rotationPolicy: Always`), and a `secretTemplate` label that puts the Secret in the operator's cache, so a renewal
  is seen at once. RSA because `AES256-SHA`, the suite one enterprise peer needs, only works with an RSA certificate
  ([ciphers](#ciphers)). The `Certificate` has a controller owner reference to the `KamailioCluster`, so it goes when
  the cluster does. Edits to it are put back on the next reconcile.
- **The rest of the pipeline doesn't change.** The Secret cert-manager writes goes through the same checks, copy,
  `tls.reload`, expiry watch and `IssuerChanged` event as a Secret written by hand. The `Certificate`'s own `Ready`
  condition, when false, is copied into `CertificateReady`'s message (an ACME order still pending, an issuer that
  doesn't exist), so `kubectl get kamailiocluster` says why no certificate has arrived.
- **Without an issuer annotation, it works as before.** The edge reads a Secret someone else writes, and the operator
  creates no `Certificate`. When the annotation is removed, the operator deletes its `Certificate`, and the Secret
  stays (unless
  cert-manager runs with `--enable-certificate-owner-ref`), so the edge goes on serving it.
- **The operator doesn't need cert-manager to run.** It is part of the cluster baseline ([decision 8](#decisions)),
  but the operator never watches `Certificate`s. It reads its own with the API reader
  (uncached, as it reads Peers' Secrets) on each reconcile of the cluster, and requeues every minute while it isn't
  `Ready`. So it starts and runs on a cluster without cert-manager's CRDs, and installing cert-manager later needs no
  restart. An issuer annotation on a cluster without the CRDs sets `CertificateReady=False` with reason
  `CertManagerMissing`. Nothing else in the reconcile fails: the fleet runs, without TLS until a certificate arrives.
- **A `Certificate` the operator doesn't own is never touched.** That is one in the namespace whose `secretName` is
  the same Secret, or one with the operator's name and no owner reference to the cluster. If there is one, the
  operator creates no `Certificate` of its own and sets `CertificateConflict=True`, naming it. The edge goes on
  serving whatever that `Certificate` writes, after the usual checks.
- **The operator's RBAC** gains `certificates.cert-manager.io`: `get`, `list` (for the conflict check), `create`,
  `update`, `patch` and `delete`. It reads no issuers, so whether an issuer exists comes from the `Certificate`'s own
  status.
- **Built as unstructured objects, not cert-manager's Go types** ([question 10](#open-questions)). The operator sets
  about ten fields and reads one condition. Importing `github.com/cert-manager/cert-manager/pkg/apis` would add
  cert-manager's module to `go.mod`, and with it the Gateway API types its ACME solver references. It would also tie
  the operator's Kubernetes libraries to cert-manager's release cadence. envtest loads cert-manager's CRDs (pinned)
  so the fields are checked against the real schema.

## TLS on Kamailio

```
listen=tls:BIND_ADDR:5061 advertise sbc.example.com:5061 name "public-tls"
```

- **One more listener, on the peer side only.** With a bind address it is on the pool's address, beside `public`'s
  UDP and TCP. Without one it is on `0.0.0.0`, as today's listeners are. The FreeSWITCH side keeps its UDP and TCP
  listeners on the pod's own address. Kamailio already record-routes twice when a call crosses listeners, so a
  dialog's later requests find their way between TLS and UDP with no new script.
- **Advertised by name.** Record-Route and Via toward peers carry `serverName`, the name the certificate holds, so a
  peer that opens a new connection for an in-dialog request can check the certificate against it. Kamailio takes the
  name as its own (`alias`). The name has to resolve to `status.signalingAddresses`. The operator doesn't manage DNS,
  and its docs say so.
- **TLS 1.2 and 1.3,** nothing older. The default TLS 1.2 suites are ECDHE with AES-GCM or ChaCha20-Poly1305. A
  Peer can add suites ([ciphers](#ciphers)).
- **Connections live as long as calls do.** `tcp_connection_lifetime` and the `tls` module's `connection_timeout` go
  up to 4 h 10 min, longer than the dialog timeout #51 set (4 h). Otherwise an idle connection would close under a long
  call with no in-dialog traffic, and the BYE would have nowhere to go. Traffic on a connection resets the timer, so a
  peer that sends keepalives keeps its connection for weeks. TCP keepalive is on, so a peer that has gone away
  without closing the connection is noticed.
- **A peer is still recognised by its source address.** TLS doesn't change who a request comes from: after the
  handshake, `permissions` and `route[SHARED_PEER]` run as they do for UDP. A stranger's handshake costs CPU before
  Kamailio drops its request. Rate limiting (`pike`, #57) covers that later.
- **A `sips:` Request-URI** is taken over TLS only. Kamailio rewrites it to `sip:` toward the node, because the hop to
  FreeSWITCH is UDP.

## Peers on TLS

```yaml
kind: Peer
metadata: {name: pbx-a}
spec:
  parentRefs: [{name: edge}]
  sources: [198.51.100.20/32]
  transport: TLS                            # UDP (the default) | TCP | TLS
  destinations: [{uri: "sip:sbc.pbx-a.example:5061"}]   # the transport comes from spec.transport
  tls:
    serverName: sbc.pbx-a.example           # SNI, and the name checked; default each destination's host
    caSecretRef: {name: pbx-a-ca}           # ca.crt: trust only these roots for this Peer
    verify: Full                            # Full (the default) | ChainOnly | None
    ciphers: ["AES256-SHA"]                 # TLS 1.2 suites this Peer may use besides the defaults
  media:
    encryption: Required                    # None (the default) | Optional | Required (#54)
```

- **`transport`** applies to the Peer's destinations: a destination URI without a `transport` parameter gets it, and
  CEL refuses one that says otherwise. With `TLS`, requests from the Peer's sources that don't arrive over TLS are
  refused (`403 TLS Required`, counted as `rejected_requests_total{reason="transport"}`). That stops a downgrade to
  plain SIP. A peer moving from UDP to TLS changes `transport` once it has moved.
- **Each TLS Peer is a client profile in `tls.cfg`** (`[client:any]` with `server_id = <peer>`). The branch toward the
  Peer selects it by setting `$xavp(tls=>server_id)` and `server_name` before the relay. The profile holds the CA list,
  the check and the ciphers. The dispatcher probes a TLS Peer's destinations from `public-tls` (`sockname=` in the
  dispatcher list), so a probe goes over the same kind of connection as the calls do.
- **`verify`** checks the certificate the peer presents when the edge connects to it. `Full` checks the chain and
  the name (`serverName`, or the destination's host). `ChainOnly` checks the chain alone, for a destination given by
  address whose certificate names something else. `None` skips the check, and the Peer gets a `Warning` condition
  that says so. A destination whose certificate fails the check can't be connected to, so its probes fail and it
  goes out of rotation like a dead one: the call fails over to the next destination or Peer, and `Available` and
  `kamailio_peer_destination_up` show it. This is the "peer with a bad certificate is refused" case.
- **`caSecretRef`** replaces the public roots for that Peer. A private CA trusts only itself, so a peer that uses
  one is pinned to it. Without it, the Peer trusts the public roots in the image. CA certificates aren't secret, so
  the operator copies `ca.crt` into the fleet's ConfigMap beside the tables. It re-reads the Secret every minute,
  as it does a Peer's `authSecretRef`.
- **Certificates peers present when they connect to us are not checked** in #53 ([question 2](#open-questions)).
  Those peers are recognised by source address, as now, and by digest once #79 lands.

### Ciphers

`tls.ciphers` lists the OpenSSL names of TLS 1.2 suites this Peer may use beyond the defaults (TLS 1.3 suites aren't
configurable per peer, and need not be).

- **`AES256-SHA` needs an RSA certificate** (RSA key exchange). The operator's own `Certificate` uses RSA. A
  Secret with an ECDSA certificate, while a Peer lists an RSA-key-exchange suite, sets `TLSLegacyCiphers`'s message to
  say that Peer can't connect.
- **When the edge connects to the Peer,** its client profile offers the defaults plus the Peer's suites. Only that
  Peer is offered them.
- **When the Peer connects to the edge,** the server can't tell which Peer is calling until the handshake is done, so
  the listener accepts the defaults plus every suite any accepted Peer lists. A client that offers a modern suite
  still gets one. Only a client that offers nothing better gets a legacy suite. Each legacy suite in use is named in
  the `KamailioCluster`'s `TLSLegacyCiphers` condition (`True`, with the Peers that asked for it), so it is visible
  and is removed when its last Peer goes ([question 3](#open-questions)).

## Requests back over the peer's connection

A peer that opened a TLS connection to the edge expects our requests in that dialog (BYE, re-INVITE, REFER's NOTIFY)
back over it. Its Contact names where it listens, which may be a private address or a port nothing answers on. With
`;alias` in its Via (RFC 5923), Kamailio's `tcp_accept_aliases` reuses the connection. Several trunks send no
`;alias`, so the edge can't rely on it:

- **The connection is written into the Contact.** On a request or reply from a TLS or TCP Peer, Kamailio adds the
  connection it came on to the Contact URI (`nathelper`'s `set_contact_alias()`: `;alias=<ip>~<port>~<proto>`).
  FreeSWITCH stores that Contact as the dialog's remote target. On FreeSWITCH's in-dialog request toward the peer,
  `handle_ruri_alias()` turns it back into the destination, and the request goes over the same connection. This
  covers calls both ways: the Contact in a peer's INVITE, and in its answer to a call we placed over a connection the
  edge opened.
- **After a Kamailio restart or failover, the latest connection wins.** That connection is gone, and the peer opens a
  new one from another port when it next sends something (keepalives usually come first). So Kamailio also records
  each TLS Peer's latest connection per source address in a memory htable (`conn`, expiring with the connection
  lifetime), and a request whose `;alias` connection no longer exists goes over the latest one from that address. If
  there is none yet, it goes to the Peer's destinations, when it has them. A peer that only connects to us and hasn't
  reconnected since the failover can't be reached until it does ([question 7](#open-questions)).
- **Our own outbound connections** to a Peer's destinations leave from the pool's address (`force_send_socket` on
  `public-tls`, as `route[TO_PEERS]` does for UDP), from an ephemeral port. Peers allow-list addresses, not ports.

## SRTP

### Which peers

`spec.media.encryption` on the Peer (#54):

| Value | Calls from the peer | Calls to the peer |
| --- | --- | --- |
| `None` (default) | Offers pass as they are | Our offer has no `a=crypto`: plain RTP |
| `Optional` | Offers pass as they are: SRTP if the peer offers keys, plain if not | Best-effort SDES: `RTP/AVP` with `a=crypto`. The peer answers with keys or without ([question 5](#open-questions)) |
| `Required` | An offer without `RTP/SAVP` and an `a=crypto` we support gets `488 SRTP Required` | `RTP/SAVP` with `a=crypto`. A plain answer fails the call |

- **The suites** are `AES_CM_128_HMAC_SHA1_80`, then `AES_CM_128_HMAC_SHA1_32`, in the order FreeSWITCH offers
  them. A per-peer list comes with the first peer that needs another one.
- **The leg toward the backend stays as it is configured.** FreeSWITCH anchors the media, so it decrypts on the
  peer's leg and re-encrypts (or not) on the backend's.
- **No DTLS-SRTP.** No peer uses it, and it is WebRTC's model. FreeSWITCH supports it, so it can come with the first
  peer that does.

### How a call gets SRTP

#54 proposed an `X-Edge-*` flag that FreeSWITCH reads, like the REFER flag. That works for a call from a peer,
because Kamailio knows the Peer before FreeSWITCH sees the call. It doesn't work for a call a backend places (#51):
FreeSWITCH sends its offer to Kamailio before Kamailio has picked the rule and its Peers, and a rule can fail over
across Peers with different settings. So the SDP is shaped where the Peer is known, in Kamailio, per branch
([question 4](#open-questions)):

- **FreeSWITCH offers best-effort SDES on every leg it places toward Kamailio** (`rtp_secure_media_outbound=optional`
  in the fixed bridge to Kamailio, for backend calls and inbound-to-Peer bridges alike): `RTP/AVP` with `a=crypto`.
  This is one fixed setting, the same for every peer.
- **Kamailio shapes each Peer branch** (`branch_route[TO_PEER]`, with `sdpops` and `textops`). For `Required`,
  `RTP/AVP` becomes `RTP/SAVP`. For `None`, the `a=crypto` lines are removed. For `Optional`, the offer is left
  alone. The Peer's answer goes back to FreeSWITCH in the profile FreeSWITCH offered (`RTP/SAVP` back to `RTP/AVP`),
  with its `a=crypto` line, which turns SRTP on.
- **Calls from a peer:** Kamailio checks the offer against the Peer's setting (the `488` above) and adds
  `X-Edge-Media: none|optional|required`. FreeSWITCH's fixed `trunks` extension reads it for a delayed offer (an INVITE
  with no SDP, where FreeSWITCH makes the offer in its 200) and for FreeSWITCH's own re-INVITEs.
- **In-dialog offers follow the same rule** (re-INVITE, UPDATE, the re-INVITE recovery sends, an offer in a 200 with
  its answer in the ACK). The dialog's Peer is in its Record-Route (`;ep=`, as now). A new Record-Route parameter
  marks calls FreeSWITCH placed, whose answers are rewritten back to `RTP/AVP`.
- **Counted:** refusals as `rejected_requests_total{reason="srtp_required"}`, and SRTP calls per Peer as
  `kamailio_srtp_calls_total{peer}`.

### Recovery

FreeSWITCH saves a leg's SRTP keys with its channel variables in the tracked row, and `sofia recover` rebuilds the
leg and re-invites the far end from them. Keeping the key is safe only with a new SSRC. With the same key, SSRC and
a restarted sequence, packets would reuse keystream, and the peer's replay check would drop them. The build checks
which of these FreeSWITCH does. The recommendation is that a recovered leg re-keys: the recovery re-INVITE offers a
new `a=crypto`, which SDES allows mid-call ([question 6](#open-questions)). `node-lost-mid-call` and
`crash-recovers-own-calls` run with an SRTP peer and check audio both ways after recovery.

## Failover, address pools and the call tracer

- **A Kamailio failover or roll** closes every TLS connection the old pod held. Peers that connect to us reconnect to
  the same address, now on the standby. The edge reconnects to Peers' destinations on its next request. Calls that
  were up keep their media, which never runs through Kamailio, and their in-dialog requests follow
  [the latest connection](#requests-back-over-the-peers-connection). sipbench's `proxy-node-lost-mid-call` runs over
  TLS too.
- **A drain** is unchanged: it waits for transactions, not connections. Connections close when the pod stops, and
  peers reconnect.
- **Address pools:** `public-tls` is on the pool's bind address, as `public` is. A pool on 1:1 NAT (an Elastic IP)
  translates TLS like any TCP, and the certificate names the name, not the address. Media addresses don't change:
  SRTP runs on the same pool addresses and RTP range.
- **The call tracer** gets each message in clear. `siptrace`'s network-layer mirroring (`trace_mode 1`) runs after
  TLS decrypts and before it encrypts, so the copy of a TLS hop reads like any other, marked as TLS. The tracer
  matches hops by address and port, which is unchanged. Media isn't traced.
- **SDES keys are in the capture.** The HEP copies, and the SIP between Kamailio and FreeSWITCH, carry `a=crypto`
  lines in clear on the private network. Anyone holding a capture of the SIP and of a call's SRTP could decrypt the
  call ([question 8](#open-questions)). The call tracer doesn't export SDP bodies. A Homer collector stores them.

## What a peer must allow

On top of [what a peer allow-lists](peers.md#what-a-peer-allow-lists) and
[what a peer must allow](outbound.md#what-a-peer-must-allow) for outbound calls:

| A TLS or SRTP peer has to | Because |
| --- | --- |
| Reach `status.signalingAddresses` on TCP 5061, and take our connections from them | Signaling over TLS, both ways |
| Use `serverName` (it resolves to the signaling addresses), not an address | That is the name the certificate holds |
| Trust the edge certificate's root, and be told before it changes | Peers that pin roots refuse a renewal from a new one |
| Keep a connection open, or reconnect when one closes | A Kamailio failover closes it; our requests go over the latest one |
| Offer and accept `AES_CM_128_HMAC_SHA1_80` or `_32` (with `Required` or `Optional`) | The suites the edge supports |

## Status, metrics and alerts

- **`KamailioCluster` status:** `status.tls` (`notAfter`, `dnsNames`, and the served chain's subjects, issuers and
  fingerprints), `CertificateReady` (reasons include `CertManagerMissing`, `InvalidAnnotation`, and the `Certificate`'s own when it
  isn't `Ready`), `CertificateAnnotations` (`UnsupportedAnnotation`),
  `CertificateConflict`, `TLSLegacyCiphers`, and `status.tables` gains `tls` (the `tls.cfg` hash, and
  the hash loaded on every pod).
- **Peer status:** `ResolvedRefs=False` for a missing `caSecretRef`, and a `Warning` condition for `verify: None`.
  `Available` already covers destinations that can't be connected to.
- **Metrics:** TLS connections open per pod (from `tls.info`), handshake failures logged with the remote address,
  and the SRTP counters above.
- **Alerts:** `EdgeCertificateExpiresSoon` (21 days), `EdgeCertificateNotReady` (the Secret has a certificate the
  operator won't serve).

## What the build checks first

Like the #44 spike, the TLS PR starts with `make check-kamailio-tls`, which runs Kamailio alone in the pinned image
and confirms what this design relies on. Anything that fails changes the design before the rest is built:

- the pinned `kamailio-ci` image ships `tls.so` and `nathelper.so`, and the `tls_threads_mode` OpenSSL 3 needs with
  JSON-RPC's and the dispatcher's timer processes;
- `tls.reload` loads a new certificate and a changed `tls.cfg` live, keeps a bad file out, and leaves an established
  connection, with a call on it, as it is. It also has to show how the operator reads back what a pod loaded, which
  `tls.reload` itself doesn't report;
- a client profile picked by `$xavp(tls=>server_id)` in a branch route; whether `verify_certificate` checks the
  name, or only the chain (if only the chain, the name is checked against `$tls_peer_san_hostname` in
  `event_route[tls:connection-out]`, or `verify: Full` is limited to `caSecretRef` pins);
- the dispatcher probing over TLS from a named socket;
- `set_contact_alias()` and `handle_ruri_alias()` across the TLS and UDP listeners, and the `conn` fallback after a
  restart;
- `siptrace`'s copies of a TLS hop are in clear;

and the SRTP PR starts with a check of FreeSWITCH 1.11.4 in the project's image:

- whether the `trunks` profile, with `inbound-late-negotiation` off, takes an `RTP/SAVP` offer with nothing set per
  call; if not, late negotiation goes on, and the header sets `rtp_secure_media_inbound`;
- whether it takes an `RTP/SAVP` answer to its `RTP/AVP` best-effort offer (if so, the answer isn't rewritten);
- what `sofia recover` does with a leg's key and SSRC.

## sipbench

**cert-manager on kind is part of the cluster** ([decision 8](#decisions)). `hack/kind.sh` installs it with the rest
of the cluster, before the operator, so every kind run has it. It is pinned to v1.21.3, the release the sandbox
cluster's baseline runs. The operator's e2e suite (`test/utils`, v1.21.1 today) moves to the same release. The
cluster setup adds a self-signed `ClusterIssuer` that makes a bench root, and a CA `ClusterIssuer` from that root. The
kind `KamailioCluster`'s `cert-manager.io/cluster-issuer` annotation names the CA issuer, so the edge's certificate
goes from issue to Secret to reload on every run. The mocks' good certificates come from the
same issuer. The bad ones (expired, wrong name, unknown CA) are made by the runner, since cert-manager won't issue an
expired certificate.

**Peer mocks** (#47's TLS mocks land here):

- a TLS peer: takes and places calls over TLS, sends no `;alias`, and listens nowhere but its own connection, so
  only a request over that connection reaches it;
- the same peer with a certificate that's expired, names another host, or comes from an unknown CA;
- a peer that negotiates only `AES256-SHA`, both ways;
- a client that won't fetch intermediates and refuses a leaf-only chain;
- an SRTP peer (`Required`): refuses a plain offer with `488`, sends and checks SRTP media (`pion/srtp`, already a
  dependency through `pion/webrtc`);
- the PBX that registers over TLS stays with #79, which reuses the TLS peer.

**Scenarios**, numbered from 200 to leave room for #52's:

| Scenario | Checks |
| --- | --- |
| `tls-call-in` | a call from the TLS peer connects with audio; Record-Route carries `serverName` |
| `tls-call-out` | a backend's call reaches the TLS peer (#51's path); the edge sends SNI and verifies the certificate |
| `tls-bad-certificate` | each bad certificate: the destination goes down, a call fails over to the next Peer, and `Available` says so |
| `tls-bye-over-their-connection` | with no `;alias`, our BYE (and a re-INVITE) reaches the peer over the connection it opened |
| `tls-and-udp` | a UDP peer and a TLS peer on one fleet, calls both ways on each |
| `tls-legacy-cipher` | the `AES256-SHA` peer connects both ways when its Peer allows the suite, and fails when it doesn't |
| `tls-full-chain` | the client that won't fetch intermediates connects |
| `tls-required` | a TLS Peer's source sending over UDP gets `403 TLS Required` |
| `tls-rotation` | cert-manager renews the edge's certificate (the runner triggers it as `cmctl renew` does) under a live call on a long-held connection; the call continues, its BYE arrives, and a new connection gets the new certificate |
| `tls-secret-by-hand` | with the issuer annotation removed, a Secret the runner writes is served; the operator's `Certificate` is gone and the Secret stays |
| `tls-issuer-annotations` | a misspelt and an unsupported `cert-manager.io/*` key are named in `CertificateAnnotations`; an invalid duration leaves the `Certificate` as it was |
| `tls-proxy-node-lost` | `proxy-node-lost-mid-call` over TLS: the peer reconnects to the standby, and our BYE reaches it |
| `srtp-call-in`, `srtp-call-out` | calls from and to the SRTP peer have SRTP audio both ways |
| `srtp-plain-refused` | a plain offer from the SRTP peer gets `488`; the mock confirms the edge never sent it one |
| `srtp-optional` | an `Optional` peer: a call with keys is SRTP, and one without is plain |
| `srtp-none` | a `None` peer gets no `a=crypto`, though FreeSWITCH offered it |
| `srtp-failover-across-peers` | a rule's `Required` Peer is down, so the `None` Peer takes the call, with plain RTP |
| `srtp-node-lost-mid-call` | `node-lost-mid-call` with an SRTP peer: audio both ways after recovery |

`call-trace-challenged` also runs over TLS, to check the tracer's copy of a TLS hop.

**envtest** covers the operator's side of cert-manager. With cert-manager's CRDs loaded (the pinned release's CRD
file in `testdata`), it checks that the `Certificate` is created from `spec.tls`, updated when `serverName`,
`dnsNames` or the issuer annotations change, and owned by the cluster. Each annotation's check, and each
unsupported or unknown key, gets a case. It also checks that a foreign `Certificate` writing the
same Secret is left alone and sets `CertificateConflict`. The existing suite, without the CRDs, checks
`CertManagerMissing`, and that nothing else in the reconcile fails.

## How the build splits

Both PRs stack on #104 until it merges, and rebase after #52 (transfers), which touches the same template.

1. **TLS (#53, closes it).** `KamailioCluster.spec.tls`, the certificate check and copy, `tls.reload` in the table
   loop, `status.tls` and the alerts. The cert-manager `Certificate` from the issuer annotations, its RBAC and
   envtest, and cert-manager in kind's cluster setup. `Peer.spec.transport` and `spec.tls`, `tls.cfg` rendering, the
   `public-tls` listener and TLS probes, `TLS Required`, `set_contact_alias` and the `conn` fallback, the connection
   lifetime. `make check-kamailio-tls`, the TLS mocks and the `tls-*` scenarios. Docs: this file's TLS half moves
   into `kamailio.md` and `peers.md`.
2. **SRTP (#54, closes it).** `Peer.spec.media.encryption` (with its CEL rule), Kamailio's SDP check and per-branch
   shaping, `X-Edge-Media`, sipbench's FreeSWITCH config (`rtp_secure_media_outbound=optional` on the bridge to
   Kamailio, the `trunks` extension reading the header), the FreeSWITCH check above, the runner's SRTP, the SRTP
   mock and the `srtp-*` scenarios, and the recovery check. FreeSWITCH's config is sipbench's: a FreeSWITCH config
   of your own needs the same two lines, and the docs say so.

The PBX peer needs both PRs. Each stands on its own: TLS without SRTP is useful to a peer that wants TLS and plain
RTP.

## Open questions

1. **Which CA issues the edge's certificate?** With an issuer annotation, cert-manager automates any CA it has an issuer
   for: public ACME CAs, commercial CAs through their ACME endpoints or an external issuer, a private CA. So this
   question is now only which CA, not how the certificate is renewed.
   - (a) The CA that issues the certificate the current deployment serves. No peer has to trust a new root when
     trunks move. It is renewed through an issuer annotation if that CA has an ACME endpoint or a cert-manager
     issuer, and by hand as a Secret if it has neither.
   - (b) A public ACME CA such as Let's Encrypt: fully automated, but certificates last 90 days or less, and its
     chain and roots have changed more often. That matters to the root-pinning PBX.
   - (c) A private CA: every peer has to install its root.
   *Recommended: (a).* Moving between CAs later is an annotation change, plus a notice to peers that pin roots.
2. **Do we check certificates peers present when they connect to us (mutual TLS)?**
   - (a) Not in #53. Peers are recognised by source address and, with #79, by digest. The listener asks for no client
     certificate.
   - (b) Ask for one and check it against the Peers' CAs. A Kamailio listener has one CA list, so a peer whose
     client certificate comes from a CA not in it would fail the handshake, even one that doesn't need checking.
   *Recommended: (a).* No peer known today needs it. A peer that does gets its own listener, with its own CA list.
3. **How does a Peer's legacy cipher apply to connections it opens to us?**
   - (a) The listener accepts the defaults plus every suite an accepted Peer lists, and the condition names them.
   - (b) A second TLS listener (another port) with the legacy suites, for the Peers that need them.
   - (c) Always accept `AES256-SHA`, with a warning.
   *Recommended: (a).* A modern client still negotiates a modern suite, the exposure lasts only while a Peer needs
   it, and there is no extra port for peers to open.
4. **How does FreeSWITCH learn whether to offer SRTP on a leg it places?**
   - (a) It always offers best-effort SDES toward Kamailio, and Kamailio shapes the SDP per Peer branch, both ways.
   - (b) #54's header: Kamailio answers a plain offer toward a `Required` Peer with `488` and `X-Edge-Media: required`,
     and FreeSWITCH's bridge retries with SRTP. That costs a round trip per call, and a rule failing over between a
     `Required` and a `None` Peer needs a retry per branch.
   - (c) A rule's Peers must share one setting, and the outbound rule tells FreeSWITCH. FreeSWITCH can't read the
     rule before it bridges, so this still needs (b)'s round trip.
   *Recommended: (a).* It keeps #51's decision that Kamailio decides and FreeSWITCH stays fixed. The cost is SDP
   rewriting in Kamailio, which the SRTP PR's first check and the `srtp-*` scenarios cover.
5. **What does `Optional` offer toward a peer?**
   - (a) `RTP/AVP` with `a=crypto` (best-effort SDES). The peer answers with keys or without, in one round trip.
   - (b) `RTP/SAVP`, retried as plain RTP on a `488`.
   *Recommended: (a).* It is what FreeSWITCH and most SBCs do for "optional", and it needs no retry.
6. **A recovered SRTP leg: keep its keys, or re-key?**
   - (a) Re-key: recovery's re-INVITE offers a new `a=crypto`.
   - (b) Keep the keys, as #54 wrote, if FreeSWITCH gives the recovered stream a new SSRC.
   *Recommended: (a) if FreeSWITCH can do it on recovery, otherwise (b) with the SSRC checked.* The same key with the
   same SSRC and a restarted sequence reuses keystream, and the peer's replay check would drop the audio.
7. **Requests to a peer that only connects to us, after a Kamailio failover.**
   - (a) The latest connection from the peer's address (the `conn` table), then its destinations. A request sent in
     the gap before the peer reconnects is lost, and the call then ends at the peer's own media or session timers.
   - (b) (a), plus a Peer setting that has the edge connect to the peer's Contact when no connection exists.
   *Recommended: (a).* The trunks that need this connect to us and keep their connection open. (b) helps only a
   peer that also listens, and that peer can have destinations.
8. **SDES keys in the SIP capture.**
   - (a) Keep capturing everything. The HEP copies and the SIP between Kamailio and FreeSWITCH stay on the private
     network, the docs say the capture is as sensitive as the media, and the call tracer never exports SDP.
   - (b) Strip `a=crypto` from the copies, which `siptrace`'s network-layer mirroring can't do. Kamailio would have to
     trace from the script, which would miss what it sends and drops.
   *Recommended: (a).* The keys protect the public leg. Anyone who can read the private network can already hear the
   backend leg, which is plain RTP.

Question 9 is decided ([below](#decided-in-review)).

10. **cert-manager's Go types, or unstructured?**
    - (a) Unstructured: about ten fields set and one condition read. No new module, and the operator's Kubernetes
      libraries stay on their own cadence. The cost is no compile-time check, which envtest with the pinned CRDs makes
      up for.
    - (b) `github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1`: typed and checked at compile time. It brings
      cert-manager's module into `go.mod`, the Gateway API types its ACME solver uses, and minimum versions of
      `k8s.io/*` and controller-runtime that follow cert-manager's releases.
    *Recommended: (a).*

Question 11 is decided too ([below](#decided-in-review)).

## Decided in review

Aaron answered two questions on 2026-12-07. The reasons stay here.

9. **The issuer is named with cert-manager's standard shim annotations** on the `KamailioCluster`: the same
   convention as Ingress and Envoy Gateway, which the people running the edge already use. The design had
   recommended a typed `issuerRef`, for CEL validation and to avoid suggesting the shims' whole set works. Those
   concerns are answered in [cert-manager](#cert-manager): the honoured annotations are listed, each value is
   checked, and any other `cert-manager.io/*` key is named in a condition and an event, never silently ignored.
   *Rejected:* a typed `spec.tls.issuerRef`; both.

And question 11:

11. **cert-manager is part of the cluster baseline, "our K8s distro".** Neither the operator nor a scenario installs
    it. `hack/kind.sh` installs it with the rest of the cluster, so every kind run has it, pinned to the release the
    sandbox cluster's baseline runs (v1.21.3). The edge's annotation names the bench CA issuer, and
    `tls-secret-by-hand` keeps the no-issuer path covered. It should add about a minute (an estimate, not measured) to
    the "Edge on kind" job, which takes about 24 minutes today.
    *Rejected:* a bench CA the runner makes, with no cert-manager on kind.
