# Kubernetes-nstats
<br/><br/>
Here we go ... another weird sidecar container


## Motivations
<br/><br/>
I've always been interested in the observability area , there are many aspect that improve performances and fix bugs   
One of the most interested aspect is te network usage.  

This is not related to "network issue"  
![network_issue](https://res.cloudinary.com/ethzero/image/upload/c_scale,w_240/v1613980289/misc/networkissue.png)
<br/><br/>

It's related to the usages

You are probably habit to see something like this for your vms  
![vm_net](https://res.cloudinary.com/ethzero/image/upload/c_scale,w_640/v1613980856/misc/vm_net.png)   
That is showing the traditional IN and OUT  
<br/><br/>

An now ... with kubernetes you can have the same related to your pod  
![pod_net](https://res.cloudinary.com/ethzero/image/upload/c_scale,w_640/v1613981338/misc/pod_net.png)   
And again you have the IN and OUT  
<br/><br/>  

But **where** this bandwidth is be used ?  

Answer is not easy , i mean
- you can profile the application 
- you can profile the vm/pod
- you can have a dedicated APM
- you can have installed a [service mesh](https://github.com/lorenzogirardi/kubernetes-servicemesh)
<br/><br/>

Service mesh is a good tool but for the reasons explained in the link ... you should promote it in the right way ... it's able to cover my question but let's assume it's a overengineering for my porpose. 

APM ... well it depends on your company/money capability  

What is missing ?  
Well even if we are in 2021 i'm habit to use **iftop** to understand the usage , the limit is that is working in runtime and i miss a long vision term.  
![iftop](https://res.cloudinary.com/ethzero/image/upload/c_scale,w_1024/v1613987085/misc/iftop.png)


<br/><br/>
<br/><br/>
## GOALs
<br/><br/>
- Monitor a kubernetes pod network with a sidecar container  
- Be able to know src-dst of the pod connections  
- Use it as sidecar  
- Try to imagine a win-win solution (aka quick and dirty)  

<br/><br/>
<br/><br/>
## Implementation (v2, Go)

The iftop + awk + python + cron + curl pipeline is replaced by one static Go binary (`nstats`):
no shell, no cron, no package manager, so it runs on the distroless `lgirardi/lg-base` image
(built with `lgirardi/lg-go`).

```
AF_PACKET (eth0) -> decode IPv4/IPv6 -> bytes per remote IP  (sender = this pod)
                 \-> sniff DNS answers + TLS SNI -> IP -> name cache
every INTERVAL: resolve names -> merge by name -> top N (+ "other") -> POST line protocol
```

### Name resolution (first hit wins)

1. **DNS answers seen on the wire**: the exact FQDN the application asked for (works for CDN/cloud IPs where PTR is useless). TTL floor 5 min.
2. **Kubernetes** (`K8S_RESOLVE=true`): pod IP -> `pod.ns`, ClusterIP -> `svc.ns.svc`, node IP -> `node.<name>`.
3. **TLS SNI** of outgoing ClientHello.
4. **Reverse DNS**, 800 ms timeout, cached (1 h hit, 10 min miss), `RDNS=false` to disable.
5. The IP.

### Output

InfluxDB line protocol on `POST /write?db=$IDB`. On izanagi it goes to **InfluxDB** (`192.168.1.28:8086`, db `test`); VictoriaMetrics (`vmsingle`) accepts the same endpoint but nothing is sent there:

```
nstat,hosts=<pod>,sender=<pod>,receiver=<fqdn> sendRate=<bps>,receiveRate=<bps> <ns>
```

Rates are bits/s over the flush interval. If sent to VictoriaMetrics instead, the points become `nstat_sendRate` and `nstat_receiveRate` with labels `hosts`, `sender`, `receiver`, `db`.
Tag values are escaped. Peers with the same name are merged; only the top `TOP` are kept, the rest goes to `receiver="other"`.
If `INFLUX` is empty the points are printed on stdout (dry run).

### Configuration

| Env | Default | |
|-----|---------|---|
| `IFACE` | `eth0` | interface to capture (must be Ethernet-like, e.g. a veth) |
| `INFLUX` | empty | `host:port` or full URL; empty = stdout |
| `IDB` | empty | `db` query parameter |
| `INTERVAL` | `60s` | flush period (min 5s) |
| `TOP` | `15` | peers kept per flush |
| `K8S_RESOLVE` | `false` | needs RBAC `get/list` on pods, services, nodes |
| `RDNS` | `true` | PTR fallback |

### Repository layout

```
main.go           config, aggregation by remote IP, flush (resolve, merge, top N, POST)
capture_linux.go  AF_PACKET raw socket (capture_other.go: stub so it builds on macOS)
decode.go         Ethernet/IPv4/IPv6/TCP/UDP, DNS response and TLS SNI parsers
names.go          IP -> name cache learned from traffic (DNS TTL floor 5 min, SNI 30 min)
resolver.go       name order above, cached reverse DNS
k8s.go            pod/service/node names from the in-cluster API (K8S_RESOLVE)
influx.go         line protocol, tag escaping, POST
nstats_test.go    decode, DNS/SNI sniffing, direction, line protocol
dashboards/       Grafana dashboard (InfluxDB)
Dockerfile        build on lgirardi/lg-go, run on lgirardi/lg-base (distroless)
```

### Build and run

```
go test ./...
docker buildx build --platform linux/amd64,linux/arm64 -t lgirardi/nstats:1.0 --push .
docker run --rm --cap-drop ALL --cap-add NET_RAW --net container:<target> -e IFACE=eth0 lgirardi/nstats:1.0   # no INFLUX: prints points
```

### Kubernetes sidecar

Running on izanagi as the `nstats` container of `pytbak-stable` (Helm release `pytbak`, values `sidecar.*`):

```yaml
      - name: nstats
        image: lgirardi/nstats:1.0
        env:
        - {name: IFACE,  value: eth0}
        - {name: INFLUX, value: "192.168.1.28:8086"}   # InfluxDB 1.x
        - {name: IDB,    value: test}
        # - {name: K8S_RESOLVE, value: "true"}          # needs RBAC, see below
        securityContext:
          runAsUser: 0
          readOnlyRootFilesystem: true
          allowPrivilegeEscalation: false
          capabilities: {drop: [ALL], add: [NET_RAW]}
        resources:
          requests: {cpu: 10m, memory: 48Mi}
          limits: {cpu: 100m, memory: 96Mi}
```

The sidecar shares the pod network namespace, so it sees the traffic of every container in the pod.
It runs as root with only `CAP_NET_RAW` (raw sockets); the filesystem is read-only.
With `K8S_RESOLVE=true` the pod ServiceAccount needs `get`/`list` on pods, services and nodes (visible to the app container too).
To write to VictoriaMetrics instead, use `INFLUX=vmsingle-vm-victoria-metrics-k8s-stack.monitoring.svc:8428`.

### Dashboard

[`dashboards/izanagi-nstats.json`](dashboards/izanagi-nstats.json): Grafana dashboard (uid `izanagi-nstats`) on InfluxDB/InfluxQL, measurement `nstat`.
Datasource chosen with the `DS` variable (InfluxDB, default uid `Pta2iiyMz`). Variables: pod (`hosts`) and peer (`receiver`);
panels: average tx/rx, last sample (freshness), tx and rx per peer (stacked, sum over the selected pods), volume per peer
(estimate: rate x 60 s / 8, assumes the default `INTERVAL=60s`). Import it from Grafana, Dashboards > New > Import.
The reference copy lives in `infrastructure-settings/monitoring/dashboards/`.

Example InfluxQL:

```
SELECT mean("sendRate") FROM "nstat" WHERE $timeFilter GROUP BY time($__interval), "receiver"
```

If the data is sent to VictoriaMetrics instead:

```
topk(10, avg_over_time(nstat_sendRate{hosts=~"$pod"}[5m]))
sum by (receiver) (nstat_receiveRate{hosts=~"$pod"})
```
