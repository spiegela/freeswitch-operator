# Spike #44 (throwaway)

The evidence behind the findings in [docs/peers.md](../../docs/peers.md#what-the-44-spike-settled). Nothing here is
shipped or built by `make`; delete the directory once #46–#50 have taken what they need.

| File | What it is |
| --- | --- |
| `kamailio.cfg` | Kamailio 6.0 with `permissions`, `dialplan`, `htable`, `uac` and `dispatcher` reading one `db_text` directory, and no static credentials |
| `tables/` | The starting tables: `version`, `address`, `dialplan`, `peer` and `cred` (htables), `uacreg`, `dispatcher.list` |
| `mock.yaml` | The sipbench mock as the peer `mockpeer`: a 407 and a 401 challenge, a registrar, a number only E.164 reaches |
| `compose.yaml`, `run.sh` | Two Kamailio pods sharing the tables, the mock, a busybox client. Each check edits a table, reloads it over JSON-RPC and checks the next request |
| `kind.sh` | One Kamailio pod on the kind cluster (namespace `spike-44`) whose tables are a projected volume of a ConfigMap and a Secret |
| `results/` | The output of the last runs |

```sh
hack/spike-44/run.sh     # compose: about 4 minutes (registrations wait out 30 s expiries)
hack/spike-44/kind.sh    # kind-freeswitch-operator: about 2 minutes (the kubelet's volume sync)
```

`run.sh` leaves nothing behind (`KEEP=1` keeps the containers); `kind.sh` deletes its namespace (`KEEP=1` keeps it).
