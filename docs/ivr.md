# IVR applications

Some backends drive a call themselves rather than take it over SIP: they play prompts, collect keys and decide where the
caller goes. A VoiceXML gateway is one. They run on the same FreeSWITCH fleet as every other call (#58), through
[`mod_httapi`](https://developer.signalwire.com/freeswitch/FreeSWITCH-Explained/Modules/mod_httapi_1049032/): FreeSWITCH
POSTs the call's state to the application's URL, runs the work in the XML it gets back, and POSTs again with the
results. The application is an HTTP service with a Deployment of its own, not a sidecar.

The working example is sipbench's: the [profile](../sipbench/freeswitch/conf/autoload_configs/httapi.conf.xml), the
[dialplan](../sipbench/freeswitch/conf/dialplan/trunks.xml) (`to-app`), an [application](../sipbench/cmd/mockivr/main.go)
and the scenarios `ivr-app` and `ivr-app-missing`.

## Sending a number to an application

A [route](routes.md) names the application in `X-Edge-App`, and its backend is the fleet:

```yaml
rules:
  - name: main-menu
    matches: [{number: {prefix: "+15550177"}}]
    filters: [{type: SetHeader, setHeader: {name: X-Edge-App, value: ivr}}]
    backendRefs: [{kind: FreeswitchCluster, name: edge}]
```

The value is the name of a profile in `httapi.conf.xml`, whose `gateway-url` is the application's Service (`IVR_URL` in the
example). Kamailio strips `X-Edge-*` from what peers send, so a caller can't pick an application. A route can set other
`X-Edge-*` headers for the application to read, up to what the route allows.

The fleet needs `mod_httapi` in `modules.conf.xml`. The image has it, and `mod_avmd`, but neither loads unless listed.

## What the application gets, and must do

- **The first request** has the call's variables: `Caller-Caller-ID-Number`, `Caller-Destination-Number`,
  `variable_sip_call_id`, and each `X-` header as `variable_sip_h_X-...`. The last request has them again. The ones
  between carry only the results and the params, so save what later steps need.
- **Any replica may get any request.** `session_id` is the call's, the same each time. State goes in `<params>`, which
  come back on every later request, or in a store the replicas share. An application that keeps calls in memory must run
  as one replica, and a restart loses its calls.
- **Answer within 30 seconds** (the profile's `timeout`), with status 200 and `Content-Type: text/xml`.
- **End the call with `<hangup/>`.** Work that ends any other way is taken for a failure (below).
- **`exiting=true` marks the last request,** sent when the call has ended, by either side. Its answer isn't run.
- **It may do only what the profile allows:** `play_and_get_digits`, `flush_dtmf`, `bridge`, and the variables those
  need. FreeSWITCH hangs up on a call whose application asks for another, or puts a `$` in what it executes.

Anything that reaches the application can drive it, and it can place calls the outbound rules allow. Limit both with
NetworkPolicy.

## Transfers

The application bridges to `sofia/trunks/<number>@<edge_outbound>`. `edge_outbound` is on the first request, as
`variable_edge_outbound`: the Kamailio that dispatches to the fleet. The leg is then a call out like any other: it needs an
[outbound rule](outbound.md), and gets that rule's caller ID, limits and Peer, TLS included. A bridge straight to the far
end goes around all of that.

The caller's `X-` headers go on the leg. The edge's routing headers don't. With `hangup_after_bridge=false` the caller comes
back to the application when the far end hangs up.

FreeSWITCH holds both legs until the transferred call ends.

## When the application fails

No answer, an error, or a profile that doesn't exist: the caller, already answered, hears the fallback tone and is hung up
on. FreeSWITCH doesn't retry the request, so an application should finish the ones it has before it stops.

## Long calls

A transferred call stays on its node for as long as it lasts. Drains and rolling updates wait for these calls as for any
other (they count FreeSWITCH's own sessions), up to `drain.maxDrainSeconds`, and end what is left. So set that above the
longest transfer worth keeping, and expect a roll to take that long per node.

## Not built yet

- A voice agent's transfer to an IVR number: an outbound rule reaches only Peers, so it can't name an application.
- A bench scenario that kills an application replica mid-call.
- Recovery of an IVR call whose node is lost.
