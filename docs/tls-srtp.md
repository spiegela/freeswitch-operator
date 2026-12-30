# TLS and SRTP

Design for SIP over TLS (#53) and SRTP toward the peers that require it (#54), both built. They were designed together
because SRTP's keys travel in the SDP, which only TLS keeps private. [What the checks found](#what-the-checks-found)
changed how each is done. The design builds on [Peers](peers.md), [routes](routes.md) and #51's [outbound
calls](outbound.md). Not built: the [`sips:` handling](#tls-on-kamailio), the [metric of open TLS
connections](#status-metrics-and-alerts), and a few [sipbench scenarios](#sipbench). The review's
[decisions](#decided-in-review), with their reasons, are recorded at the end.

Why now: an enterprise PBX peer that requires both TLS and SRTP is the next trunk to move, and every outside peer
live on the deployment this edge replaces uses TLS with SRTP. #53 and #54 gate moving any of those trunks. Carrier
trunks stay on UDP with plain RTP, and both stay per-peer choices. Media never passes through Kamailio, so TLS
doesn't protect it: a Peer on plain RTP sends its audio in the clear between the peer and FreeSWITCH. Which Peers do
that is shown, counted, and can be refused per cluster ([media policy](#media-policy)).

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
9. **Plain media is visible, and a cluster can refuse it.** Every Peer says whether its media is encrypted, calls are
   counted per Peer as SRTP or plain, and `KamailioCluster.spec.media.minimumEncryption: Required` refuses a Peer on
   plain RTP unless it names why ([media policy](#media-policy)).
10. **SDES keys are only as safe as what carries and stores them.** A Peer whose TLS suite has no forward secrecy is
    flagged, and every place that keeps keys is handled like recorded audio ([ciphers](#ciphers),
    [capture](#failover-address-pools-and-the-call-tracer)).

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
  named ([below](#cert-manager)). The CA is the deployment's choice ([decision 1](#decided-in-review)).
- **The operator checks the certificate before any pod sees it.** It parses `tls.crt` and `tls.key` and checks that the
  key matches, that the leaf names `serverName` and every one of `dnsNames`, that it is in date, and that the chain is
  complete: every certificate after the leaf signs the one before it, and the last one is issued by a root, not by an
  intermediate that's missing. Only a certificate that passes is copied into the fleet's Secret
  (`<name>-kamailio-credentials`, beside the `cred` table), which the pods mount. A bad one sets
  `CertificateReady=False`, naming the problem, and the pods keep the last good one. So an incomplete chain or a wrong
  name is never served, even by a pod that restarts.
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
- **Annotations aren't spec,** so a change to them doesn't bump the cluster's generation. The controller therefore
  watches every change to the cluster, not only its generation. CEL can't check annotations, so the controller does.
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
  condition, when false and the Secret has no good certificate, is copied into `CertificateReady`'s message (an ACME
  order still pending, an issuer that doesn't exist), so `kubectl get kamailiocluster` says why no certificate has
  arrived.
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
- **Built as unstructured objects, not cert-manager's Go types** ([decision 10](#decided-in-review)). The operator sets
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
- **No listener until a certificate is served.** Kamailio won't start with a TLS server domain that has no
  certificate, so the `public-tls` listener and the TLS routes are rendered into the config only once the operator
  serves one. Until then a TLS Peer's destinations are listed inactive.
- **A `sips:` Request-URI: not built.** The design took one over TLS only and rewrote it to `sip:` toward the node,
  because the hop to FreeSWITCH is UDP. As built, Kamailio takes one over any transport and leaves the scheme as it is.

## Peers on TLS

```yaml
kind: Peer
metadata: {name: pbx-a}
spec:
  parentRefs: [{name: edge}]
  sources: [198.51.100.20/32]
  transport: TLS                            # UDP | TCP | TLS; unset, each destination's URI decides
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
  CEL refuses one that says otherwise. Unset, nothing changes from today: each destination's URI picks its
  transport, UDP when it names none, and no request is refused for its transport. With `TLS`, requests from the
  Peer's sources that don't arrive over TLS are refused (`403 TLS Required`, counted as
  `rejected_requests_total{reason="transport"}`). That stops a downgrade to plain SIP. A peer
  moving from UDP to TLS changes `transport` once it has moved.
- **Each TLS Peer is a client profile in `tls.cfg`** (`[client:any]` with `server_id = <peer>`). The branch toward the
  Peer selects it by setting `$xavp(tls=>server_id)` before the relay, and sets `$xavp(tls=>server_name)` to
  `serverName` (or the destination's host): that is both the SNI and the name checked. The profile holds the CA list,
  the check and the ciphers. Its own `server_name` is a placeholder, `<peer>.peer.invalid`, which Kamailio requires
  and never sends: Kamailio picks a profile by `server_name` before `server_id`, so two Peers with the same real name
  would otherwise share the first one's profile ([what the checks found](#what-the-checks-found)).
- **The edge probes a TLS Peer's destinations itself.** The dispatcher's probes can't carry a Peer's profile, so its
  pinging is off for TLS destinations. Every 10 s `route[TLS_PROBE]` sends each one an `OPTIONS` with its Peer's
  profile, from `public-tls`, and sets the destination's state from the answer (`dispatcher.set_state`). An answer the
  dispatcher would count as up (`2xx`, `403`, `404`, `405`) makes it active; two failures in a row, as
  `ds_probing_threshold`, inactive. So a destination whose certificate fails the check goes inactive like a dead one,
  and `kamailio_peer_destination_up` follows.
- **A changed profile closes the Peer's connections.** Kamailio reuses a connection by address and port, whatever
  profile opened it, so a new CA, `verify` or `ciphers` would only apply to the next connection. When a Peer's profile
  changes, the operator has each pod close the connections to its destinations once the new `tls.cfg` is loaded, and
  the next request connects with the new profile.
- **Peers that share a destination address share its connection.** For the same reason, two TLS Peers with a
  destination at the same address and port use one connection, opened with whichever Peer's profile connected first.
  Both Peers get a `TLSConnectionShared` condition naming the address and the other Peer. Give them one Peer, or
  the same TLS settings.
- **`verify`** checks the certificate the peer presents when the edge connects to it. `Full` checks the chain and the
  name (`serverName`, or the destination's host). `ChainOnly` checks the chain alone, for a destination given by address
  whose certificate names something else. `None` skips the check, and the Peer gets `TLSVerification=False`, which says
  so. A destination whose certificate fails the check can't be connected to, so its probes fail and it goes out of
  rotation like a dead one: the call fails over to the next destination or Peer, and `Available` and
  `kamailio_peer_destination_up` show it. This is the "peer with a bad certificate is refused" case.
- **`caSecretRef`** replaces the public roots for that Peer. A private CA trusts only itself, so a peer that uses
  one is pinned to it. Without it, the Peer trusts the public roots in the image, looked up in their directory
  (`ca_path`): loaded from the bundle, they take 33 MB of Kamailio's shared memory at a reload. CA certificates
  aren't secret, so the operator copies `ca.crt` into the fleet's ConfigMap beside the tables. It re-reads the
  Secret every minute, as it does a Peer's `authSecretRef`.
- **Certificates peers present when they connect to us are not checked** in #53 ([decision 2](#decided-in-review)).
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
  and is removed when its last Peer goes ([decision 3](#decided-in-review)).
- **`AES256-SHA` has no forward secrecy, and that reaches the SRTP keys.** With RSA key exchange, anyone who records
  that Peer's TLS and later gets the edge's private key can read the SIP, so the SDES keys in it, so the recorded audio.
  The operator's `Certificate` makes a new key on every renewal (`rotationPolicy: Always`), which bounds a leaked key to
  the calls of one certificate's life, as long as old keys don't outlive it elsewhere (etcd backups, copies of the
  Secret; #64's `docs/data-handling.md`, not written yet, is to list them). A shorter `cert-manager.io/duration` narrows
  it further while such a Peer exists. A Peer whose `ciphers` include a suite without forward secrecy and whose
  `media.encryption` isn't `None` gets `TLSForwardSecrecy=False`, naming the suite. The fix is the peer moving to ECDHE.
  Until then the condition is the record that the risk is known ([decision 17](#decided-in-review)).

## Requests back over the peer's connection

A peer that opened a TLS connection to the edge expects our requests in that dialog (BYE, re-INVITE, REFER's NOTIFY)
back over it. Its Contact names where it listens, which may be a private address or a port nothing answers on. With
`;alias` in its Via (RFC 5923), Kamailio's `tcp_accept_aliases` reuses the connection. Several trunks send no
`;alias`, so the edge can't rely on it:

- **The connection is written into the Contact.** On a request or reply that came over TLS, Kamailio adds the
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
  reconnected since the failover can't be reached until it does ([decision 7](#decided-in-review)).
- **Our own outbound connections** to a Peer's destinations leave from the pool's address (`force_send_socket` on
  `public-tls`, as `route[TO_PEERS]` does for UDP), from an ephemeral port. Peers allow-list addresses, not ports.

## SRTP

### Which peers

`spec.media.encryption` on the Peer (#54):

| Value | Calls from the peer | Calls to the peer |
| --- | --- | --- |
| `None` (default) | Offers pass: SRTP if the peer offers keys, plain if not | Our offer has no `a=crypto`: plain RTP |
| `Optional` | The same | Best-effort SDES: `RTP/AVP` with `a=crypto`. The peer answers with keys or without ([decision 5](#decided-in-review)) |
| `Required` | An offer without `RTP/SAVP` and an `a=crypto` we support, or with another audio section beside it, gets `488 SRTP Required` | `RTP/SAVP` with `a=crypto`. A plain answer fails the call |

- **The suites** are `AES_CM_128_HMAC_SHA1_80`, then `AES_CM_128_HMAC_SHA1_32`, in the order FreeSWITCH offers
  them. A per-peer list comes with the first peer that needs another one. Keys with neither suite, and no plain
  alternative, get `488 SRTP Suite Not Supported` whatever the setting: FreeSWITCH would answer them with no audio.
- **A PBX set to best-effort SRTP by capability negotiation** (RFC 5939, `a=tcap`/`a=acap` under `RTP/AVP`) offers no
  `a=crypto`, so `Required` refuses it: set the PBX's trunk to SRTP only.
- **The leg toward the backend stays as it is configured.** FreeSWITCH anchors the media, so it decrypts on the
  peer's leg and re-encrypts (or not) on the backend's.
- **No DTLS-SRTP.** No peer uses it, and it is WebRTC's model. FreeSWITCH supports it, so it can come with the first
  peer that does.

### Media policy

A call's media goes straight between the peer and FreeSWITCH's pool address, never through Kamailio, so TLS on the
signaling doesn't protect it. A Peer on `None`, or on `Optional` when the peer offers no keys, sends its audio in the
clear over the public network. For a deployment that carries health data that has to be a decision someone made and
can see, not a default nobody noticed ([decision 16](#decided-in-review)).

```yaml
kind: KamailioCluster
metadata: {name: edge}
spec:
  media:
    minimumEncryption: Required             # None (the default) | Required
---
kind: Peer
metadata: {name: carrier-a}
spec:
  parentRefs: [{name: edge}]
  transport: UDP
  media:
    encryption: None
    plainRTPReason: "Carrier offers no SRTP on this trunk; accepted in risk assessment RA-12"
```

- **Every Peer says whether its media is encrypted.** `MediaEncrypted` is `True` for `Required`, and `False` for
  `None` (reason `PlainRTP`) and `Optional` (reason `PlainRTPPossible`), with `plainRTPReason` in the message when it
  is set.
- **The cluster lists them.** `status.plainMediaPeers` names each Peer that can send plain RTP, with its reason, so
  one `kubectl get kamailiocluster -o yaml` answers which trunks carry audio unencrypted.
- **Each call is counted by what it got.** `kamailio_media_calls_total{peer, media="srtp|rtp"}`, from the SDP answer
  Kamailio relays (an `a=crypto` line in it, or none). An `Optional` Peer falling back to plain RTP shows up as a
  count, not as a missing one.
- **`minimumEncryption: Required` refuses plain Peers that don't say why.** A Peer below it with no `plainRTPReason`
  gets `Accepted=False` (reason `EncryptionBelowMinimum`) and isn't rendered into the tables, so its requests are
  dropped unanswered like any unknown source's ([peers](peers.md)), and the edge places no calls to it. With a reason
  it is accepted, and listed in `plainMediaPeers`. The reason is free text meant to point at whatever accepts the risk; the
  operator only checks that it isn't empty. CEL refuses `plainRTPReason` on a `Required` Peer. The floor is the
  controller's, since CEL can't see the cluster from a Peer.
- **Setting the floor on a running cluster** refuses Peers without a reason at once. `status.plainMediaPeers` shows
  beforehand which ones need a reason or a change.
- **The default is `None`,** today's behaviour. The docs say a deployment carrying health data sets `Required`.

### How a call gets SRTP

#54 proposed an `X-Edge-*` flag that FreeSWITCH reads, like the REFER flag. That works for a call from a peer,
because Kamailio knows the Peer before FreeSWITCH sees the call. It doesn't work for a call a backend places (#51):
FreeSWITCH sends its offer to Kamailio before Kamailio has picked the rule and its Peers, and a rule can fail over
across Peers with different settings. So the SDP is shaped where the Peer is known, in Kamailio, per branch
([decision 4](#decided-in-review)):

- **FreeSWITCH offers both on every leg it places toward Kamailio**
  (`rtp_secure_media_outbound=optional:AES_CM_128_HMAC_SHA1_80:AES_CM_128_HMAC_SHA1_32` on the bridge): two audio
  sections on one port, `RTP/SAVP` with `a=crypto`, then `RTP/AVP` without. This is one fixed setting, the same for
  every peer.
- **Kamailio leaves each Peer one of them** (`branch_route[TO_PEER]`, with `sdpops` and `textops`): for `Required`, the
  `RTP/SAVP` section; for `None`, the `RTP/AVP` one; for `Optional`, the `RTP/SAVP` one rewritten to `RTP/AVP` with its
  keys. A `Required` Peer is skipped when FreeSWITCH's offer has no keys (a config without the setting), and the call
  gets `488 SRTP Required` when no other Peer is left.
- **Toward FreeSWITCH, keys always come with `RTP/SAVP`,** the only profile it takes them with. A peer's offer or answer
  with keys under `RTP/AVP` is rewritten, and FreeSWITCH's answer to such an offer goes back as `RTP/AVP`.
- **A plain answer from a `Required` Peer** goes to FreeSWITCH with port 0, on which it ends the call: the peer gets a
  BYE, and the backend `488`.
- **In-dialog offers follow the same rule** (re-INVITE, UPDATE, the re-INVITE recovery sends, an offer in a 200). The
  dialog's Peer is in its Record-Route (`;ep=`, as now). FreeSWITCH's later offers in a call have one section, the
  negotiated one, and stay as they are. T.38 fax has no SRTP, so a `Required` Peer's calls can't switch to it.
- **Counted:** refusals as `rejected_requests_total{reason="srtp_required"}` (or `srtp_suite`, for a peer's offer whose
  keys are all for suites the edge doesn't have: `488 SRTP Suite Not Supported`), and every call per Peer as SRTP or
  plain in `kamailio_media_calls_total{peer, media}` ([media policy](#media-policy)).

**A FreeSWITCH config of your own needs** that variable on every bridge toward Kamailio: calls backends place, inbound
rules' calls to a Peer, transfers, and an IVR application's (exported before `httapi`). Without it, `None` Peers work
as before, `Optional` ones get plain RTP, and calls to `Required` ones are refused. Calls from peers need nothing.

### Recovery

FreeSWITCH saves a leg's SRTP keys with its channel variables in the tracked row, and `sofia recover` rebuilds the
leg and re-invites the far end from them. On its own it restores the old key and the old SSRC with a new sequence, so
packets could reuse keystream, and the peer's replay check would drop them. **So the project's FreeSWITCH build has a
patch** (`images/freeswitch-base/patches/0003-recover-srtp-rekey.patch`): a recovered SRTP leg gets a new key, offered in
the recovery re-INVITE (SDES allows that mid-call), and a new SSRC ([decision 6](#decided-in-review)).
`make check-freeswitch-srtp` kills FreeSWITCH under an SRTP call, recovers it and checks both. A FreeSWITCH image
without the patch should not recover SRTP calls.

The recovery's re-INVITE reaches Kamailio before the dispatcher list names the replacement's node. The operator admits
the node to its set first, so `route[FROM_NODE]` knows it, and the re-INVITE goes over the peer's connection with the
Peer's SRTP shaping like any other request from a node.

## Failover, address pools and the call tracer

- **A Kamailio failover or roll** closes every TLS connection the old pod held. Peers that connect to us reconnect to
  the same address, now on the standby. The edge reconnects to Peers' destinations on its next request. Calls that
  were up keep their media, which never runs through Kamailio, and their in-dialog requests follow
  [the latest connection](#requests-back-over-the-peers-connection). sipbench's `tls-proxy-node-lost` checks it.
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
  call ([decision 8](#decided-in-review)). The call tracer doesn't export SDP bodies. A Homer collector stores them.
- **Stored keys are handled like recorded audio.** A Homer store, and FreeSWITCH's tracked rows (which hold each
  leg's keys for [recovery](#recovery)), can decrypt any SRTP someone captured. They get the access control and
  retention recorded audio would. Tracked rows go when the call ends (#64). A Homer store's retention is the
  deployment's, and #64's `docs/data-handling.md` (not written yet) is to list it with every other place keys are kept
  ([decision 18](#decided-in-review)).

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
  fingerprints), `CertificateReady` (reasons when it's false include `CertManagerMissing`, `InvalidAnnotation`,
  `SecretNotFound`, `CertificateInvalid`, and `CertificateNotReady` with the `Certificate`'s own reason in the message),
  `CertificateAnnotations` (`UnsupportedAnnotation`), `CertificateConflict`, `TLSLegacyCiphers`, and `status.tables`
  gains `tls` (the hash of the `tls.cfg` copy each pod loaded, [below](#what-the-checks-found)).
- **`KamailioCluster` media status:** `status.plainMediaPeers` (`status.media` is the fleets' media addresses), each Peer that can send plain RTP with its reason.
- **Peer status:** `ResolvedRefs=False` for a missing `caSecretRef`, `TLSVerification=False` for `verify: None`,
  `TLSConnectionShared=True` when another TLS Peer has a destination at the same address and port,
  `MediaEncrypted`, `TLSForwardSecrecy=False` for an SRTP Peer allowed a suite without forward secrecy, and
  `Accepted=False` with reason `EncryptionBelowMinimum`. `Available` already covers destinations that can't be
  connected to.
- **Metrics:** the certificate's expiry (`freeswitch_operator_certificate_expiry_timestamp_seconds`), handshake failures
  logged with the remote address, and the SRTP and media counters above. The design's count of open TLS connections per pod (from `tls.info`) isn't built.
- **Alerts:** `EdgeCertificateExpiresSoon` (21 days), `EdgeCertificateNotReady` (`CertificateReady` false for 15
  minutes, whatever the reason).

## What the build checks first

Like the #44 spike, the TLS PR started with `make check-kamailio-tls`, which runs Kamailio alone in the pinned image,
to confirm what this design relied on before the rest was built. The questions, as they stood
([the answers](#what-the-checks-found) are below):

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

and the SRTP PR started with a check of FreeSWITCH 1.11.4 in the project's image:

- whether the `trunks` profile, with `inbound-late-negotiation` off, takes an `RTP/SAVP` offer with nothing set per
  call; if not, late negotiation goes on, and the header sets `rtp_secure_media_inbound`;
- whether it takes an `RTP/SAVP` answer to its `RTP/AVP` best-effort offer (if so, the answer isn't rewritten);
- what `sofia recover` does with a leg's key and SSRC.

### What the checks found

`make check-kamailio-tls` ran against Kamailio 6.0.8 (`kamailio-ci:6.0-alpine`, OpenSSL 3). What passed as designed:
`tls.so`, `nathelper.so` and `tcpops.so` ship in the image (`tls_threads_mode` is a core parameter in 6.0); a profile
picked by `server_id` connects with its CA and refuses another; `tls.reload` loads a new certificate and profile live,
keeps an established connection, and keeps a bad file out; `set_contact_alias()` and `handle_ruri_alias()` send a
request back over the peer's connection, and the `conn` table over its latest after a restart; `siptrace`'s copies of
a TLS hop are in clear. Three things failed, and the design changed:

1. **Kamailio 6.0 doesn't check the name.** `verify_certificate` checks the chain alone: a certificate for another
   name from the Peer's CA was accepted. `event_route[tls:connection-out]`, the design's fallback, never runs for
   `t_relay` traffic (tm clears the send context before the TLS connect), and checking `$tls_peer_san_hostname` on
   the first reply is too late, as the INVITE has gone. Upstream added a profile attribute, `verify_server_name`, on
   master only (f9ef0ddd23, with 0e5e43e2ec for OpenSSL 4), in no release yet. **So the project builds its own
   Kamailio image** (`images/kamailio`): the pinned `kamailio-ci` 6.0 image with `tls.so` rebuilt from 6.0.8 plus those
   two commits, kept as a patch file. It is published like the other images and covered by the CVE rescan. The check
   proves it: a wrong-name certificate from the Peer's CA is refused under `Full` and accepted under `ChainOnly`. The
   image goes once a Kamailio release has the attribute.
2. **The dispatcher's probes can't use a Peer's profile.** They go out through tm, which swaps the transaction's
   xavps back before the send, so `$xavp(tls)` set in `event_route[tm:local-request]` never reaches the connect;
   there is no dispatcher attribute for a profile; and a `[client:<ip>:<port>]` profile matches the local address,
   not the peer's. A probe with the default profile fails the check, so a private-CA destination would never come up.
   **So the edge probes TLS destinations from the script** ([peers on TLS](#peers-on-tls)): `route[TLS_PROBE]` on an
   `rtimer`, `uac_req_send()` with the Peer's xavp, and `dispatcher.set_state` from `event_route[uac:reply]`. The check
   proves it: a private-CA destination goes active, a call reaches it, it goes inactive when stopped and the call
   fails over to the next, and it comes back.
3. **A profile's `server_name` wins over `server_id`,** and connections are reused by address whatever profile opened
   them. So profiles get a placeholder name, a changed profile closes its Peer's connections, and Peers sharing an
   address are flagged ([peers on TLS](#peers-on-tls)).

And two things the design had left open:

- **Reading back what a pod loaded.** `tls.reload` reports nothing. The operator writes each `tls.cfg` also under a
  name made from its content and the certificate and CA files it names (`tls-<hash>.cfg`), points the module at it
  (`cfg.set_now_string tls config`, which needs `cfg_rpc`), and calls `tls.reload`. A pod whose volume the kubelet
  hasn't updated yet fails to load a file that isn't there, so the reload is retried until it succeeds, as for the
  other tables, and a hash of that file's name is what `status.tables` records.
- **Closing a connection.** `tls.kill` leaves open a connection a TCP reader process holds. The operator marks the
  address in a memory htable (`tlsprobe`, `close::<ip:port>`), and `route[TLS_PROBE]` closes it with `tcpops`'
  `tcp_close_connection()` on its next run.

### What the SRTP checks found

`make check-freeswitch-srtp` runs FreeSWITCH 1.11.4 with the edge's config against a scripted peer. It takes an
`RTP/SAVP` offer with nothing set per call, and the backend's leg stays plain. Four things weren't as the design had
them:

1. **Its "optional" offer isn't best-effort SDES.** It is two audio sections, so Kamailio removes one, rather than
   rewriting one line.
2. **It refuses `a=crypto` under `RTP/AVP`** with `488`, each way. `rtp_allow_crypto_in_avp` takes such an answer, but
   answers such an offer with a refused first section, so it isn't used: Kamailio rewrites the profile.
3. **It takes a plain answer to an offer that had keys,** and connects as plain RTP. So Kamailio has to end that call for
   a `Required` Peer. Port 0 does it.
4. **Recovery reused the key and the SSRC,** hence the [patch](#recovery).

`X-Edge-Media` wasn't built: FreeSWITCH refuses an INVITE with no SDP (`480`, no third-party call control), and its own
re-INVITEs keep what the call negotiated, so nothing would read it.

`make check-kamailio-srtp` runs the policy between a scripted node and Peers, and `make check-srtp-call` whole calls:
a TLS and SRTP peer, Kamailio, FreeSWITCH and a backend, with tones heard both ways.

## sipbench

**Built:** the kind edge has `spec.tls`, and the runner is a TLS peer, with SRTP or without. Every scenario in the
table below has a file, but for these:

- `srtp-minimum-encryption` and `srtp-failover-across-peers`: not yet.
- `tls-call-in`, `tls-call-out` and `tls-full-chain`: other scenarios check them. `tls-and-udp` calls both ways, the TLS
  endpoints refuse an edge that sends no SNI, and the runner trusts only the bench root while the edge's certificate
  comes from an intermediate, so no TLS call connects without the full chain. Record-Route isn't checked.
- `tls-secret-by-hand` and `tls-issuer-annotations`: the operator's tests cover them
  (`kamailio_tls_envtest_test.go`, `kamailio_tls_test.go`), not a scenario.

**cert-manager on kind is part of the cluster** ([decision 8](#decisions)). `hack/kind.sh` installs it with the rest
of the cluster, before the operator, so every kind run has it. It is pinned to v1.21.3, the release the sandbox
cluster's baseline runs. The operator's e2e suite (`test/utils`) uses the same release. The
cluster setup adds a self-signed `ClusterIssuer` that makes a bench root, and a CA `ClusterIssuer` for it and one
for an intermediate. The kind `KamailioCluster`'s `cert-manager.io/cluster-issuer` annotation names the
intermediate's, so the edge's certificate goes from issue to Secret to reload on every run. The mocks' good
certificates come from the root. The bad ones (expired, wrong name, unknown CA) are made by the runner, since
cert-manager won't issue an expired certificate.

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
| `tls-bye-over-their-connection` | with no `;alias`, our BYE reaches the peer over the connection it opened |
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
| `srtp-optional` | an `Optional` peer: a call with keys is SRTP, and one without is plain, and `kamailio_media_calls_total` counts one of each |
| `srtp-minimum-encryption` | under `minimumEncryption: Required`, a `None` Peer with no reason is refused and its call is dropped unanswered; with a reason it is accepted, takes calls, and is listed in `plainMediaPeers` |
| `srtp-none` | a `None` peer gets no `a=crypto`, though FreeSWITCH offered it |
| `srtp-failover-across-peers` | a rule's `Required` Peer is down, so the `None` Peer takes the call, with plain RTP |
| `srtp-node-lost-mid-call` | `node-lost-mid-call` with an SRTP peer: audio both ways after recovery |

`call-trace-challenged` was to run over TLS too, to check the tracer's copy of a TLS hop. It doesn't yet;
`make check-kamailio-tls` checks that the copies are in clear.

**envtest** covers the operator's side of cert-manager. With cert-manager's CRDs loaded (the pinned release's CRD
file in `testdata`), it checks that the `Certificate` is created from `spec.tls`, updated when `serverName`,
`dnsNames` or the issuer annotations change, and owned by the cluster. Each annotation's check, and each
unsupported or unknown key, gets a case. It also checks that a foreign `Certificate` writing the
same Secret is left alone and sets `CertificateConflict`. The existing suite, without the CRDs, checks
`CertManagerMissing`, and that nothing else in the reconcile fails.

## How the build splits

Both are merged, after #51 and #52 (transfers), which touch the same template.

1. **TLS (#53, closes it).** `KamailioCluster.spec.tls`, the certificate check and copy, `tls.reload` in the table
   loop, `status.tls` and the alerts. The cert-manager `Certificate` from the issuer annotations, its RBAC and
   envtest, and cert-manager in kind's cluster setup. `Peer.spec.transport` and `spec.tls`, `tls.cfg` rendering, the
   `public-tls` listener and `route[TLS_PROBE]`, the project's Kamailio image, `TLS Required`, `set_contact_alias` and the `conn` fallback, the connection
   lifetime. `make check-kamailio-tls`, the TLS mocks and the `tls-*` scenarios. Docs: a summary
   in `kamailio.md` and `peers.md`, with the detail kept here.
2. **SRTP (#54).** `Peer.spec.media.encryption` and `plainRTPReason` (with their CEL rules),
   `KamailioCluster.spec.media.minimumEncryption`, `MediaEncrypted`, `TLSForwardSecrecy`, `status.plainMediaPeers`
   and `kamailio_media_calls_total`, Kamailio's SDP check and per-branch shaping, sipbench's FreeSWITCH config, the
   recovery patch, and the three checks. Six of the eight `srtp-*` scenarios followed
   ([sipbench](#sipbench)).

The PBX peer needs both PRs. Each stands on its own: TLS without SRTP is useful to a peer that wants TLS and plain
RTP.

## Decided in review

Aaron approved the recommended answers to questions 1–8 and 10 on 2026-12-07, and answered 9 and 11 the same day.
The reasons stay here.

1. **The edge's certificate comes from the CA that issues the one the current deployment serves.** No peer has to
   trust a new root when trunks move. It is renewed through an issuer annotation if that CA has an ACME endpoint or a
   cert-manager issuer, and by hand as a Secret if it has neither. Moving between CAs later is an annotation change,
   plus a notice to peers that pin roots.
   *Rejected:* a public ACME CA such as Let's Encrypt (certificates of 90 days or less, and its chain and roots have
   changed more often, which matters to the root-pinning PBX); a private CA (every peer has to install its root).
2. **No mutual TLS in #53.** Peers that connect to us are recognised by source address and, with #79, by digest. The
   listener asks for no client certificate. No peer known today needs one. A peer that does gets its own listener,
   with its own CA list.
   *Rejected:* asking for a client certificate and checking it against the Peers' CAs. A Kamailio listener has one CA
   list, so a peer whose client certificate comes from a CA not in it would fail the handshake, even one that
   doesn't need checking.
3. **The listener accepts the default suites plus every suite an accepted Peer lists,** and the `TLSLegacyCiphers`
   condition names them. A modern client still negotiates a modern suite, the exposure lasts only while a Peer
   needs it, and peers have no extra port to open.
   *Rejected:* a second TLS listener on another port for the legacy suites; always accepting `AES256-SHA`.
4. **FreeSWITCH always offers SRTP and plain RTP toward Kamailio, and Kamailio shapes the SDP per Peer branch,** both
   ways. This keeps #51's decision that Kamailio decides and FreeSWITCH stays fixed. The cost is SDP rewriting in
   Kamailio, which `make check-kamailio-srtp` and `make check-srtp-call` cover.
   *Rejected:* #54's header, with Kamailio answering `488` and FreeSWITCH retrying with SRTP (a round trip per call,
   and a retry per branch when a rule fails over between a `Required` and a `None` Peer); a rule's Peers sharing one
   setting that the rule tells FreeSWITCH (FreeSWITCH can't read the rule before it bridges, so this still needs the
   round trip).
5. **`Optional` offers `RTP/AVP` with `a=crypto`** (best-effort SDES). The peer answers with keys or without, in one
   round trip. It is what FreeSWITCH and most SBCs do for "optional", and it needs no retry.
   *Rejected:* `RTP/SAVP`, retried as plain RTP on a `488`.
6. **A recovered SRTP leg re-keys:** recovery's re-INVITE offers a new `a=crypto`, and the stream has a new SSRC.
   FreeSWITCH does neither by itself, so the project's build is [patched](#recovery).
   The same key with the same SSRC and a restarted sequence reuses keystream, and the peer's replay check would drop
   the audio.
7. **Requests to a peer that only connects to us go over its latest connection after a Kamailio failover** (the `conn`
   table), then to its destinations. A request sent in the gap before the peer reconnects is lost, and the call then
   ends at the peer's own media or session timers. The trunks that need this connect to us and keep their connection
   open.
   *Rejected:* a Peer setting that has the edge connect to the peer's Contact when no connection exists. That helps
   only a peer that also listens, and such a peer can have destinations.
8. **The SIP capture keeps SDES keys.** The HEP copies and the SIP between Kamailio and FreeSWITCH stay on the private
   network, the docs say the capture is as sensitive as the media, and the call tracer never exports SDP. The keys
   protect the public leg. Anyone who can read the private network can already hear the backend leg, which is plain
   RTP.
   *Rejected:* stripping `a=crypto` from the copies. `siptrace`'s network-layer mirroring can't do that, and tracing
   from the script would miss what Kamailio sends and drops.
9. **The issuer is named with cert-manager's standard shim annotations** on the `KamailioCluster`: the same
   convention as Ingress and Envoy Gateway, which the people running the edge already use. The design had
   recommended a typed `issuerRef`, for CEL validation and to avoid suggesting the shims' whole set works. Those
   concerns are answered in [cert-manager](#cert-manager): the honoured annotations are listed, each value is
   checked, and any other `cert-manager.io/*` key is named in a condition and an event, never silently ignored.
   *Rejected:* a typed `spec.tls.issuerRef`; both.
10. **The `Certificate` is built as an unstructured object,** not with cert-manager's Go types. The operator sets about
    ten fields and reads one condition. No new module comes in, and the operator's Kubernetes libraries stay on their
    own cadence. envtest with the pinned CRDs makes up for the missing compile-time check.
    *Rejected:* `github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1`, which brings cert-manager's module into
    `go.mod`, the Gateway API types its ACME solver uses, and minimum versions of `k8s.io/*` and controller-runtime that
    follow cert-manager's releases.
11. **cert-manager is part of the cluster baseline, "our K8s distro".** Neither the operator nor a scenario installs
    it. `hack/kind.sh` installs it with the rest of the cluster, so every kind run has it, pinned to the release the
    sandbox cluster's baseline runs (v1.21.3). The edge's annotation names the bench CA issuer, and
    the operator's tests keep the no-issuer path covered. It should add about a minute (an estimate, not measured) to
    the "Edge on kind" job, which takes about 24 minutes today.
    *Rejected:* a bench CA the runner makes, with no cert-manager on kind.

After the build's first checks ([what the checks found](#what-the-checks-found)), Aaron approved on 2026-12-07:

12. **Backport `verify_server_name` into the project's own Kamailio image,** rather than give up the name check.
    `verify: Full` is the default, and a check of the chain alone lets anyone with a certificate from the same CA pose
    as the peer: for a public CA, anyone at all. The backport is two upstream commits to one module, kept as a patch
    file, built in the repository and rescanned like the other images.
    *Rejected:* limiting `Full` to Peers with a `caSecretRef` (still any certificate from that CA); checking the name
    in the script on the first reply (the INVITE has already gone); waiting for a Kamailio release with it.
13. **Probe TLS destinations from the script** with the Peer's profile, and turn the dispatcher's pinging off for them.
    *Rejected:* probing with the default profile (a private-CA destination never comes up, and a probe opening the
    connection first would set its verification for the calls too); no probes for TLS destinations (a dead one stays
    in rotation).
14. **Accept the address-reuse limits, and make them visible.** One connection per address is Kamailio's design. A
    profile change closes the Peer's connections. Two TLS Peers at one address get `TLSConnectionShared`, not a
    refusal, as both may be right (one peer reached under two names), and the operator can't tell.

Aaron asked on 2026-12-09 for the media gaps found when the design was read against HIPAA's transmission-security
rule to be closed in the design:

15. **Every call is counted as SRTP or plain** (`kamailio_media_calls_total{peer, media}`), and every Peer carries
    `MediaEncrypted`. Media goes straight to FreeSWITCH, so a plain leg is audio in the clear on the public network.
    *Rejected:* counting SRTP calls only (an `Optional` Peer falling back shows up as nothing).
16. **A cluster floor, `minimumEncryption`, with exceptions named per Peer** (`plainRTPReason`). Carrier trunks that
    offer no SRTP can still be carried, but only as a named exception that status lists.
    *Rejected:* SRTP required of every Peer (a carrier with no SRTP couldn't be carried at all); a floor with no
    exceptions (the same); a second `KamailioCluster` for plain carriers (the fleet and pool addresses twice).
17. **The `AES256-SHA` Peer's SRTP keys: key rotation and a condition, not a refusal.** Without forward secrecy a later
    leak of the edge's key exposes recorded calls, so the key rotates on each renewal and `TLSForwardSecrecy` records
    the risk until the peer moves to ECDHE.
    *Rejected:* refusing SRTP over a suite without forward secrecy (that peer's calls would go plain, which is worse).
18. **Stored SDES keys are handled like recorded audio:** a Homer store and FreeSWITCH's tracked rows, to be listed in
    #64's `docs/data-handling.md` with their retention and who can read them. Stripping keys from the capture stays
    rejected, as in question 8.
