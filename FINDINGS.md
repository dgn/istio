# Istiod — Gateway API controller: bugs & security findings

Scope: `pilot/pkg/config/kube/gateway/`, `pilot/pkg/config/kube/gatewaycommon/` and the parts of
`pilot/pkg/config/kube/agentgateway/` named below (istiod's Gateway API translation and
gateway-provisioning path), plus the `kube-gateway` chart template and the `krt` helpers they call.
Findings 9 and 10 are in `agentgateway/` — new code, and where two of the three newest bugs are.

**Method / trust level.** Every line quoted below was re-read directly out of the working tree in
this pass (`awk`/`grep` dumps of the file contents at the stated line numbers), at
`395d811050` on `master`. An earlier draft of this report was produced from notes that turned out to be
partly fabricated — a helper and a file that do not exist in this checkout, and a
`SecretAllowed` signature that does not match the code — and the automated review caught it. That
draft is gone; nothing below is carried over from it. Each finding cites the call chain that makes
it reachable. A second pass, with network access to the pinned dependencies, changed the status of
three findings, so evidence is split by kind:

- **read** — every quoted line in this tree, plus the sources the findings lean on that the sandbox
  could not reach before: `sigs.k8s.io/gateway-api v1.7.0` (Go types *and* the generated CRDs under
  `config/crd/experimental/`), `k8s.io/apimachinery v0.37.1`, and Kubernetes `release-1.33`
  `pkg/apis/core/validation/validation.go`.
- **executed** — `extractServicePorts`, `uniquePortName` and `sanitizeListenerNameForPort` copied
  verbatim from `deploymentcontroller.go:906-986` into a standalone harness (type names and
  `istio.io/istio/pkg/slices` substituted; the real package does not link here — istio's module graph
  does not fit on this disk) and run against the inputs quoted in findings 1 and 4. The harness is
  scratch, not part of this repo.
- **still not executed** — no istio test binary, no API server. Every "the API server rejects X" step
  below is the validator read at source, not a cluster that reproduced it.

A third pass added a second harness, for the overlay path in finding 8: `strategicMergePatchYAML`,
`patchHandleUnmarshal` and the post-patch guard copied verbatim out of `deploymentcontroller.go`, built
against the pinned `k8s.io/api` / `k8s.io/apimachinery` v0.37.1 and run. That harness is what turned
finding 8 from "I think the patch can rewrite `kind`" into output. Findings 9 and 10 are read-only
again, but read against two dependencies the first pass could not reach: the agentgateway control-plane
API (`PolicyTarget_ServiceTarget.Port` is proto3 `optional`, `resource.pb.go:10465`) and
`sigs.k8s.io/gateway-api v1.7.0`'s `BackendTLSPolicy` CEL rules (`backendtlspolicy_types.go:126-127`).

### Which of these a user can actually hit

Asked directly: *are these real user-facing bugs?* Of the eleven rows below, seven are things a user
can hit today, three are CRD-blocked hardening notes, and one (5) is cosmetic; the three that are not
are severities I have dropped from Medium to Low. "Not user-facing" means a real cluster
cannot reach the bad state through the API as it is installed today, because the Gateway API CRD
rejects the input the code forgot to handle. That is still worth a guard — CRDs and code ship
independently, and finding 1a is precisely what that skew looks like — but it is not something a
user will hit, and it should not be read in the same breath as the rows above it.

| # | User-facing? | Severity | Where | Summary |
|---|---|---|---|---|
| 1b | **Yes** — any namespace allowed to create a Gateway; cross-tenant when reached from a ListenerSet attached to a shared Gateway | **High** | `deploymentcontroller.go:909-912` → `:938-948` | a listener on `15021` duplicates the status port → the Service is rejected → provisioning for that Gateway wedges permanently, with no status saying so |
| 2 | **Yes** — a TLS listener with ≥2 `certificateRefs` where the first does not resolve | **Medium** | `conversion.go:2450-2488` | a count is used as an index and the conversion error is discarded → the listener serves the proxy's **default identity** while reporting `Programmed=True` |
| 7 | Yes, on upgraded clusters with a custom gateway template | **Medium** (crash) | `deploymentcontroller.go:837-843` | unchecked type-assertion chain on the rendered pod template; a panic here kills istiod, since `controllers.Queue` does not recover |
| 6 | **Yes** — anyone who labels or annotates a Gateway | **Low / Medium** (integrity) | chart `kube-gateway.yaml:49-71` + `deploymentcontroller.go:504-530` | a Gateway's own labels/annotations are rendered onto the provisioned pod template and override istiod's settings there; four keys are protected |
| 8 | **Yes** — anyone who can create a Gateway and a ConfigMap in their own namespace | **Medium / High** (privilege escalation where istiod may write DaemonSets) | `deploymentcontroller.go:729-751` (guard) vs `:794-798`, `:867-874` | a `parametersRef` overlay rewrites the rendered object's `kind`; the identity guard compares `ObjectMeta` only, so a tenant turns their gateway Deployment into a DaemonSet istiod creates — *executed* |
| 9 | **Yes** — every `BackendTLSPolicy` that targets a Service by port number | **Medium** | `agentgateway/policy_collection.go:170-186` | the parsed port is discarded (`_, convErr := strconv.Atoi`) so `Port` stays unset = *all ports*; an unresolvable named port degrades the same way, and conflict detection cannot see the overlap |
| 10 | **Yes** — a Gateway with `spec.tls.backend.clientCertificateRef`, or a backend shared by two Gateways | **Medium** | `agentgateway/policy_collection.go:221-242` vs `listener.go:399-428` | the client certificate is dropped — silently — when the ref names a namespace (grant-checked one file over) or when ≥2 Gateways route to the backend |
| 1a | No — both CRDs reject `port: 0` at admission | **Low** (hardening; this *is* the CRD-skew bug) | `deploymentcontroller.go:938-948` | a 0-valued port yields the port name `-auto--0` for every such listener |
| 3 | No — `tls.mode` carries `default: Terminate` in both CRDs | **Low** (panic-hardening) | `conversion.go:1902,1905` | `*l.TLS.Mode` dereferenced where the other five readers nil-guard |
| 4 | No — no input I could construct exceeds the bound | **Low** (hardening) | `deploymentcontroller.go:961-975` | the collision-avoidance loop is bounded one iteration short of its own limit |
| 5 | Partially — no user-visible symptom in normal operation | **Low** | `gatewaycommon/gatewayclass.go:96-98` | the `AlreadyExists`-is-transient branch is dead code; today that means one spurious error log, plus a trap if `IsConflict` is ever "fixed" |

Finding 1 is two rows because its halves are not equally reachable; the detail is still the one
section below.

---

## 1. A listener that collides with the managed Service's ports wedges gateway provisioning — **High (1b) / Low (1a)**

**Where**
- `pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go:397-411, 425`
- `pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go:906-953` (`extractServicePorts`)
- `pilot/pkg/config/kube/gatewaycommon/gateway_utils.go:139-157`
- `manifests/charts/istio-control/istio-discovery/files/kube-gateway.yaml:346-354`
- rejection side: `sigs.k8s.io/gateway-api v1.7.0` ListenerSet/Gateway CRDs, and Kubernetes'
  `ValidateService` (`pkg/apis/core/validation/validation.go`)

**Two ways in, one sink.** Both end at the same place: `extractServicePorts` emits whatever port it
is handed, and a single invalid Service port aborts the whole rendered object — (1a) a ListenerSet
listener whose `port` was never set arrives as `port: 0`; (1b) a listener on the chart's own
health-check port `15021` is emitted next to the hardcoded status port. The failure behaviour after
the rejection is identical and is described once. **1b is reachable with the CRDs this tree pins;
1a is not** — see "what the CRD does and does not stop" below, which is where I had this backwards.

**The chain (1a)**

`ListenerEntry.Port` is a Go value type, so a listener decoded without one reads as `0`, and istiod
has a helper that treats `0` as "unset". That helper is `ListenerEntryPortNumber`:

```go
// gateway_utils.go:146-157
func ListenerEntryPortNumber(l gatewayv1.ListenerEntry) (gatewayv1.PortNumber, error) {
    if l.Port != 0 { return l.Port, nil }
    switch l.Protocol {
    case gatewayv1.HTTPProtocolType:  return 80,  nil
    case gatewayv1.HTTPSProtocolType: return 443, nil
    }
    return 0, fmt.Errorf("protocol %v requires a port to be set", l.Protocol)
}
```

Everything that consumes a ListenerSet listener *except the provisioning path* calls it — the
kube-gateway data plane
(`gateway/gateway_collection.go:162`), the agentgateway data plane
(`agentgateway/gateway_collection.go:266`), and conflict detection
(`gatewaycommon/listener_conflict.go:158`) — and the data plane reports the failure properly
(`gateway/conversion.go:2228-2232`: `Accepted=False / UnsupportedProtocol`).

One consumer does not: the controller that provisions the Gateway's Service.

```go
// deploymentcontroller.go:406-408 — no port validation
for _, listener := range set.Spec.Listeners {
    s := ConvertListenerSetToListener(listener)   // gateway_utils.go:139-142: a pure Go cast
    listenersFromListenerSets = append(listenersFromListenerSets, s)
}
...
// deploymentcontroller.go:425
Ports: extractServicePorts(gw, listenersFromListenerSets),
```

```go
// deploymentcontroller.go:926-930 — no zero check either
for i, l := range allListeners {
    if portNums.Contains(l.Port) { continue }
    portNums.Insert(l.Port)
    ...
    svcPorts = append(svcPorts, corev1.ServicePort{ Name: name, Port: l.Port, ... })  // :938-943
}
```

```yaml
# kube-gateway.yaml:348-354
  ports:
  {{- range $key, $val := .Ports }}
  - name: {{ $val.Name | quote }}
    port: {{ $val.Port }}          # -> port: 0
```

`portNums` is created empty at `:915` — the `status-port`/`15021` entry is appended to `svcPorts` at
`:909-914` but never inserted into the set — so nothing filters `0` and it is emitted verbatim. The
API server rejects `port: 0`, `apply()` fails, and the caller aborts the whole document set on the
first error:

```go
// deploymentcontroller.go:462-466
for _, t := range rendered {
    if err := d.apply(gi.Controller, t, input); err != nil {
        return fmt.Errorf("apply failed: %v", err)
    }
}
```

**How the failure behaves.** `Reconcile` propagates the error to a *bounded* queue:

```go
// deploymentcontroller.go:162-164
dc.queue = controllers.NewQueue("gateway deployment",
    controllers.WithReconciler(dc.Reconcile),
    controllers.WithMaxAttempts(5))
```

```go
// pkg/kube/controllers/queue.go:183-194
if err != nil {
    retryCount := q.queue.NumRequeues(key) + 1
    if retryCount < q.maxAttempts {
        ...
        q.queue.AddRateLimited(key)
        return true
    }
    q.log.Errorf("error handling %v, and retry budget exceeded: %v", formatKey(key), err)
}
q.queue.Forget(key)
```

So the signature is five rate-limited attempts (default controller rate limiter: 5 ms base,
doubling) — each one re-applying the ServiceAccount and Deployment before failing on the Service —
then the key is dropped and `Forget` resets its counter. **This is a silent stall, not a retry
loop**: after the burst nothing happens to that Gateway until an unrelated event re-queues it, and
each such event (including any change to a ListenerSet attached to it, `:170-172`) burns another
five attempts against the same rejection. Operationally that is worse than a loud loop: the only
trace is one `retry budget exceeded` error line per burst, and this controller reports the failure
nowhere else — it writes no conditions at all, its one status-subresource write being the
controller-version annotation at `:773-781`.

**Impact**

`kube-gateway.yaml` renders ServiceAccount, Deployment, **Service**, HPA, PDB in one stream, in that
order. One invalid port in the Service means:

1. The Service is never updated — not the invalid entry, and not any other port added in the same
   change, because the whole object is rejected.
2. For a port-less HTTP listener the two halves also disagree even if (1) were fixed by skipping the
   entry: the proxy listens on 80 (`ListenerEntryPortNumber`) while the Service publishes nothing on
   80, so the listener can never take traffic. One root cause, two failure modes.
3. `apply` returns on the first failure, so the **HPA and PDB for that Gateway are never applied**
   and stay stale indefinitely.
4. After the 5-attempt burst the key is dropped, so the Gateway is left silently out of date — and
   nothing *from istiod* says so: this controller writes no conditions and has no event recorder, and
   its workqueue is built with `MetricsProvider: nil` (`pkg/kube/controllers/queue.go:97`), so even
   the client-go queue depth is not exported.
5. Nothing self-heals. The invalid object is a *ListenerSet*, normally owned by a different team than
   the Gateway's; until an admin deletes it, every subsequent change to the Gateway — and to every
   other ListenerSet attached to it — is blocked behind the same failing patch.

**What the CRD does and does not stop.** `ListenerEntry.Port` is `+required` at the API layer, so the
`port: 0` case is mostly closed by validation, while the `15021` case is not closed at all:

```yaml
# sigs.k8s.io/gateway-api v1.7.0, config/crd/experimental/…_listenersets.yaml, listeners[]
required:
- name
- port
- protocol
# on the port schema: format: int32, maximum: 65535, minimum: 1
```

A ListenerSet listener with no `port`, or with `port: 0`, is rejected before istiod sees it. On a
cluster whose ListenerSet CRD matches the Go types, **1a cannot happen** — and `ListenerEntryPortNumber`
exists for a state the schema no longer admits. It becomes reachable when the CRD and the types
disagree: istiod does not install these CRDs (the comment at `deploymentcontroller.go:787` sends
admins to `manifests/extras/listenerset.yaml`, a path that does not exist in this tree, so it arrives
out of band), and an older or hand-edited CRD feeds istiod's typed client objects whose `Port` is 0.
So 1a is a skew / defense-in-depth bug — still worth fixing, because istiod's own data plane already
implements the correct rule and the provisioning path is the one consumer that ignores it — but it is
not the tenant-reachable story I first wrote.

**1b is the tenant-reachable one.** The status port is missing from `portNums` (`:915` creates an
empty set; the `status-port`/`15021` entry goes only into `svcPorts`, `:909-914`), so the dedup at
`:927` cannot see `15021` and a listener on it is emitted as a second Service port. Executed against
the real `extractServicePorts` (see *Method*):

```
listener {name: mesh, port: 15021, protocol: TCP}
  -> [status-port/15021, mesh/15021]     # two Service ports, both stamped Protocol: TCP (:941)
listener {name: web,  port: 15021, protocol: HTTP}
  -> [status-port/15021, web/15021]      # same — appProtocol does not save it
```

and Kubernetes rejects two Service ports with the same `(protocol, port)` pair:

```go
// kubernetes release-1.33, pkg/apis/core/validation/validation.go, ValidateService
// Check for duplicate Ports, considering (protocol,port) pairs
key := core.ServicePort{Protocol: port.Protocol, Port: port.Port}
_, found := ports[key]
if found {
    allErrs = append(allErrs, field.Duplicate(portPath, key))
}
```

There is no `appProtocol` escape hatch in that check, and `extractServicePorts` stamps
`corev1.ProtocolTCP` on every entry it appends (`:941`; UDP only via the QUIC extra at `:944-951`).
A `Gateway` listener on `15021` passes the Gateway CRD (`minimum: 1`, and nothing reserves the mesh
port — `grep -n "15021\|StatusPort"` over `gateway/` and `gatewaycommon/` hits only the hardcoded
`:911`), and any namespace may create a Gateway of class `istio`. So everything above — the rejected
patch, the five attempts, the silence — is reachable from one ordinary namespaced Gateway, with no
ListenerSet, no `allowedListeners` grant and no version skew.

The fix for 1b is one line: seed the set from the port the function itself just published
(`portNums.Insert(15021)` next to `:915`) so "one Service port per listener port" actually holds. The
executed control case shows what correct looks like — 63 listeners on distinct ports plus one
ListenerSet listener → 64 Service ports, no duplicates, no zero. For the record, the rejection that
1a relies on is `validation.IsValidPortNum` (apimachinery `pkg/util/validation/validation.go`:
`1 <= port && port <= 65535`), reached from `validateServicePort`.

That inverts the isolation the ListenerSet feature is built on. The data-plane collector goes out of
its way to report every ListenerSet failure **on the ListenerSet** and keep going —
`gateway/gateway_collection.go:98-150` returns a status for the child object (`ReportUnsupportedListenerSet`,
`ReportNotAllowedListenerSet`, `ReportListenerSetStatus`) rather than failing the parent. The
provisioning path has no such isolation: an invalid child resource breaks its parent, and the tenant
who created it cannot fix the parent, or even undo it themselves without an admin.
Through 1b the same wedge needs no delegation at all: any namespace that may create a Gateway, or
attach a ListenerSet (`spec.allowedListeners`, see below), can take a shared gateway's provisioning
offline by naming a port it is not supposed to use.

**Fix** — validate where the data plane does, and don't duplicate the rule:
in the loop at `deploymentcontroller.go:406`, call `ListenerEntryPortNumber(listener)` and either
skip the listener on error or record the condition on the ListenerSet, then
set `Port` on the converted listener to the returned value so HTTP/HTTPS-on-80/443 also publishes
the right Service port. Belt-and-braces, `extractServicePorts` should skip `l.Port == 0` (and reject
out-of-range ports) rather than trust its input.

---

## 2. TLS listener silently drops its only valid certificate — **Medium**

**Where** `pilot/pkg/config/kube/gateway/conversion.go:2444-2488, 2545` (`buildTLS`)

```go
if len(tls.CertificateRefs) > 2 { ... }              // :2444 — at most 2 refs reach the loop
credNames := make([]string, len(tls.CertificateRefs)) // :2450
validCertCount := 0                                   // :2451
for i, certRef := range tls.CertificateRefs {
    ...
    if !sameNamespace {
        if !grants.SecretAllowed(...) { combinedErr = joinErrors(...); continue }  // :2461-2469
    }
    cred, err := buildSecretReference(ctx, certRef, gw, secrets)
    if err != nil { combinedErr = joinErrors(combinedErr, err); continue }         // :2472-2475
    credNames[i] = cred                                                            // :2477
    validCertCount++
}
if validCertCount == 0 { return out, combinedErr }     // :2480-2482
if validCertCount == 1 { out.CredentialName = credNames[0] }  // :2484-2485  <-- index 0
else { out.CredentialNames = credNames }                     // :2486-2487
...
return out, nil                                         // :2545 — combinedErr never returned
```

Two defects, five lines apart.

**(a) count used as an index.** `credNames[0]` is the valid credential only if ref *0* is the one
that worked. With two refs and ref 0 rejected — secret missing/malformed
(`buildSecretReference`, `:2568-2587`) or cross-namespace without a grant (`:2459-2470`) —
`validCertCount == 1` and `out.CredentialName = ""`, while the valid ref 1 is discarded. Because
more than 2 refs are rejected at `:2444`, `validCertCount >= 2` implies every slot is filled, so
`CredentialNames` cannot contain an empty string: the single-credential path is the only one
affected.

The listener does not fail — it silently picks up the wrong identity. With an empty
`CredentialName` the server chain matches neither the `ISTIO_MUTUAL` case nor the credential case in
`pilot/pkg/networking/core/listener.go:176-183` and lands in `default:`, which derives the SDS name
from `serverTLSSettings.ServerCertificate` — empty for a `credentialRef`-based Gateway. Empty paths
make `SdsCertificateConfig.GetResourceName()` return `""` (`pkg/security/security.go:538-543`), and
`constructSdsSecretConfig` then falls back to `SDSDefaultResourceName` = `"default"`
(`pilot/pkg/security/model/authentication.go:206-211, 252-257`,
`pilot/pkg/security/model/authentication.go:39`). The filter chain therefore subscribes to the
proxy's *default* SDS secret instead of the referenced certificate: the listener comes up serving
the node's default key pair (or nothing, if the agent has no default), and nothing reports that the
configured certificate was skipped.

**(b) the error is dropped.** Any partial failure returns `nil` at `:2545`; `combinedErr` is only
returned when *all* refs failed (`:2480-2482`). So a Gateway that references a nonexistent secret,
or a cross-namespace secret with no ReferenceGrant, reports the listener as resolved and programmed
whenever another ref happens to be valid. That also defeats the stated purpose of the ordering
comment at `:2457-2458` — the not-permitted message is constructed and then thrown away.

**Fix** — collect the valid names into a slice instead of tracking a count, and return what you
collected:

```go
valid := make([]string, 0, len(tls.CertificateRefs))
...  valid = append(valid, cred)
switch len(valid) {
case 0:     return out, multierror.Append(combinedErr, errors.New("no valid certificateRefs found"))
case 1:     out.CredentialName = valid[0]
default:    out.CredentialNames = valid
}
return out, combinedErr
```

Returning `combinedErr` is a status-visible change (a partially broken listener starts reporting
`ResolvedRefs=False`, which is the point) — the golden status files will need reviewing.

---

## 3. Unguarded `*l.TLS.Mode` in the east-west listener check — **Low**, not reachable with the pinned CRDs

**Where** `pilot/pkg/config/kube/gateway/conversion.go:1898-1909`, called from `:2251`

```go
func unexpectedEastWestWaypointListener(l k8s.Listener) bool {
    if l.Port == 15008 {
        return l.Protocol != k8s.ProtocolType(protocol.HBONE) ||
            l.TLS == nil || *l.TLS.Mode != k8s.TLSModeTerminate      // :1902  nil deref
    }
    if l.Protocol == k8s.TLSProtocolType && l.TLS != nil && *l.TLS.Mode == k8s.TLSModePassthrough {
        return false                                                 // :1905  nil deref
    }
    return true
}
```

`TLSMode` is `*TLSModeType`; both sites test `l.TLS != nil` and then dereference `Mode` unchecked.
Every other reader of the same field guards it:

- `gatewaycommon/conversion.go:236` — `ptr.OrEmpty(l.TLS.Mode) == TLSModeTerminate`
- `gatewaycommon/conversion.go:270` — `l.TLS != nil && l.TLS.Mode != nil && ...`
- `agentgateway/gateway_collection.go:305` and `:502` — `l.TLS.Mode != nil && ...`
- `pilot/pkg/serviceregistry/ambient/networks.go:277` — `l.TLS.Mode != nil && ...`

Grepping `pilot/` for `.TLS.Mode` outside tests leaves `conversion.go:1902,1905` as the only place
that dereferences a listener's `TLS.Mode` without checking it. The check runs inside the listener
collection (`buildListener`), and `pkg/kube/krt` has no `recover()` — a panic there takes istiod
down, not just that Gateway.

**Why it is Low and not Medium.** The CRD says so explicitly rather than leaving me to assume: in
both schemas the `tls` object has **no `required:` list** — the only `required:` on a listener is
`[name, port, protocol]` (`/tmp/gateways.yaml:1298-1301`, same shape in the ListenerSet CRD) —
while `mode` carries `default: Terminate` (`/tmp/gateways.yaml:1249-1250`). The API server fills
`mode` in whenever `tls` is present, and rejects a `tls`-less HTTPS listener, so neither nil state
is constructible through the API. It stays on the list as a guard the code should have, not as a
bug a user can hit; `deploymentcontroller.go:837-843` below is the same class of defect that *is*
reachable.

**Reachability, stated honestly:** the Gateway API CRD defaults `tls.mode` to `Terminate`, so an
object written through a current CRD cannot arrive with `Mode == nil`. Structural-schema defaults
are applied on write, though, not on read: an object persisted before that default existed keeps
`mode` unset in etcd, and a cluster whose CRDs were installed or upgraded out-of-band is not
guaranteed otherwise. So this is panic-hardening against a stale or non-conformant object, not a
confirmed live crash. Given the cost — a whole control plane — matching the other five call sites is
worth it.

**Fix:** `ptr.OrEmpty(l.TLS.Mode) != k8s.TLSModeTerminate` / `== k8s.TLSModePassthrough`; better, one
`tlsMode(l.TLS) k8s.TLSModeType` helper for all six sites.

---

## 4. `uniquePortName` has an unguarded negative slice bound — **Low**, and not shown reachable

**Where** `pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go:961-975`

```go
func uniquePortName(name string, port int32, used sets.Set[string]) string {
    if len(name) > 63 { name = name[:63] }
    candidate := name
    for suffix := fmt.Sprintf("-%d", port); used.Contains(candidate); suffix += "x" {
        trimmed := name
        if len(trimmed)+len(suffix) > 63 {
            trimmed = trimmed[:63-len(suffix)]     // :969 — negative bound once len(suffix) > 63
        }
        candidate = trimmed + suffix
    }
    used.Insert(candidate)
    return candidate
}
```

`suffix` gains one `x` per iteration, so `63-len(suffix)` goes negative after about 58 iterations and
the slice expression would panic; neither `pkg/kube/controllers` nor `pkg/queue` has a `recover()`
(`grep -rn "recover()" pkg/kube/controllers/*.go pkg/queue/*.go` → no matches), so a panic there would
take istiod down with it. This began as a Medium DoS with a construction to go with it. **Running the
function removed the construction, and with it the severity.**

Forcing iteration *i+1* requires the candidate iteration *i* is about to produce to be in `used`
already, and each such candidate can be planted as an earlier listener's own name. 57 planters drive
the loop 58 times, and 58 listeners is inside the CRD's `maxItems: 64` on `listeners` — so the
listener count is not what stops it:

```
E3 target name len=63 valid-per-CRD=true
E3 needed planter 58 is "-40000xxxx…x" (len 63): NOT a valid listener name per CRD pattern -> chain stops
E3 planters required: 57 (+1 target = 58 listeners; CRD maxItems for listeners is 64)
E3 CRD-valid chain ran; last port name="aaaa…aaa" len=63 validServicePortName=true
```

The chain halts one planter short of the bound, and for a principled reason. Listener names must match
`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$` (Gateway and ListenerSet alike,
`maxLength: 253`), while `sanitizeListenerNameForPort` only rewrites `.` to `-`; so no name the CRD
accepts can sanitize to a string starting with `-` — exactly what the 59th iteration needs to find in
`used`. Injecting that invalid name by hand still did not panic. The input is therefore not
demonstrated to exist, and what protects this line is listener-name validation, not the array cap.

What is left is a hardening note and an invariant worth writing down: the code is safe *because*
`used` can never hold a name beginning with a dash, and nothing in the file says so. Give `used`
another source — a configured status-port name, a second caller — and the bound goes live with istiod
as the blast radius. Deciding the bound before slicing also hands the caller an exit:

```go
for i := 0; ; i++ {
    suffix := fmt.Sprintf("-%d%s", port, strings.Repeat("x", i))
    if len(suffix) >= 63 {
        return ""                       // caller skips the listener rather than duplicating a name
    }
    candidate := name[:min(len(name), 63-len(suffix))] + suffix
    if !used.Contains(candidate) {
        used.Insert(candidate)
        return candidate
    }
}
```

---

## 5. `reconcileClass` keys its "conflict is not an error" branch on the wrong predicate — **Low**

On the user-facing question this one is honestly *cosmetic* today: the visible symptom is one
`error handling ..., retrying` log line per race, because the queue retries and the next pass wins.
Its weight is as a trap for the next reader, not as a live bug.

**Where** `pilot/pkg/config/kube/gatewaycommon/gatewayclass.go:95-104`, duplicated verbatim at
`pilot/pkg/config/kube/agentgateway/gatewayclass.go:115-124`

```go
_, err := c.classes.Create(gc)
if err != nil && !kerrors.IsConflict(err) {
    return err                                                            // :97
} else if err != nil && kerrors.IsConflict(err) {
    // This is not really an error, just a race condition
    log.Infof("Attempted to create GatewayClass/%v, but it was already created", class)   // :100
}
if err != nil {
    return err                                                            // :102-103
}
```

The intent — log a lost create race, return no error — is stated at `:99` and never achieved. The
reason matters for the fix, and it is not what the first revision of this document said.

`kerrors.IsConflict` matches `metav1.StatusReasonConflict`. A `Create` that loses to an existing
object gets reason `AlreadyExists` — same 409, different reason — so `IsConflict` is false, the first
branch returns at `:97`, and `:98-101` is dead code. That matches the repo's own convention: create
races are handled with `IsAlreadyExists` (`pkg/kube/kclient/helpers.go:25`,
`pkg/webhooks/validation/controller/controller.go:229`,
`pilot/pkg/serviceregistry/kube/controller/autoserviceexportcontroller.go:144`), while the only three
`IsConflict` call sites under `pilot/` and `pkg/` are this pattern twice plus
`pilot/pkg/status/manager.go:44`, a status *update* conflict, where `Conflict` is the right predicate.
Read out of the pinned library this time, and it holds. `k8s.io/apimachinery v0.37.1`,
`pkg/api/errors/errors.go`:

```go
func IsConflict(err error) bool {                                   // :548
	reason, code := reasonAndCodeForError(err)
	if reason == metav1.StatusReasonConflict {
		return true
	}
	if _, ok := knownReasons[reason]; !ok && code == http.StatusConflict {
		return true
	}
	return false
}
```

`metav1.StatusReasonAlreadyExists` is a member of `knownReasons` (`:52`), so a lost create race
satisfies neither branch: `IsConflict` is false, the error returns at `:97`, and `:98-101` cannot
execute. `IsAlreadyExists` (`:542`) is the predicate that matches it.

What the code costs today is narrower than I first wrote, and I am correcting that: the error does
return, the queue re-attempts, and the next `Reconcile` short-circuits at `:76-79` because the peer
that won the race created the object, after which `Forget` resets the counter. So a startup race does
not endanger the 25-attempt budget (`:49-51`), and "a cluster silently missing a builtin
GatewayClass until istiod restarts" was overstated — dropping the key needs 25 *consecutive*
failures, i.e. a persistent error such as a webhook refusing the create. What is left:

- every builtin class is reconciled in one pass (`:67-72`) under a single queue key,
  `types.NamespacedName{}` (`:63`), with errors aggregated — so one persistently failing class burns
  the shared budget for all of them and drops the key for the whole set at once. That coupling is the
  point of this finding, and it is invisible from the code's shape.
- the log line at `:100` can never print, so a reader (or an operator told "the benign race is
  logged") draws the wrong conclusion about which errors are tolerated.

**Fix:** in both copies, immediately after `Create`:
`if kerrors.IsAlreadyExists(err) { log.Infof(...); return nil }`, and delete the dead `else if`.
Whichever form is chosen should land in both files — they are the same code, and only one of them is
in this audit's scope.

---

## 6. A Gateway's own labels and annotations override istiod's settings on the pod template — **Low / Medium** (integrity)

**Where**: `deploymentcontroller.go:504-530`,
`manifests/charts/istio-control/istio-discovery/files/kube-gateway.yaml:49-71`,
`pilot/pkg/features/experimental.go:159-161`, `pkg/kube/inject/template.go:406-417`.

This is the finding that came out of asking "is it user-facing?" rather than out of reading for
bugs. It is **not** a cross-tenant escalation — the limits below are checked, not assumed — but
unlike 1a/3/4 it is reachable by an ordinary user doing an ordinary thing, and it degrades
something istiod relies on.

**The chain.** `PILOT_ENABLE_GATEWAY_API_COPY_LABELS_ANNOTATIONS` defaults to **true**
(`experimental.go:159`), so `extractInfrastructureMetadata` hands back *the Gateway object's own*
labels and annotations whenever `spec.infrastructure` does not set its own
(`deploymentcontroller.go:515-530`). The only filtering in the path is `translateInfraMeta`'s
prefix skip:

```go
504	func translateInfraMeta[K ~string, V ~string](meta map[K]V) map[string]string {
505		infra := make(map[string]string, len(meta))
506		for k, v := range meta {
507			if strings.HasPrefix(string(k), "gateway.networking.k8s.io/") {
508				continue // ignore this prefix to avoid conflicts
509			}
510			infra[string(k)] = string(v)
511		}
512		return infra
513	}
```

That map is rendered straight into the Deployment's pod template (`kube-gateway.yaml:49-71`). What
is protected is exactly four keys — `kubectl.kubernetes.io/last-applied-configuration` and three
`gateway.istio.io/*` keys, dropped by `omit` (`template.go:372-386`) — plus whatever sits in a
`strdict` *after* the user map, because `mergeMaps` is last-write-wins (`template.go:406-417`):

```yaml
59	      labels:
60	        {{- toJsonMap
61	          (strdict
62	            "sidecar.istio.io/inject" "false"
63	            "service.istio.io/canonical-name" .DeploymentName
64	            "service.istio.io/canonical-revision" "latest"
65	           )
66	          .InfrastructureLabels
67	          (strdict
68	            "gateway.networking.k8s.io/gateway-name" .Name
```

`gateway.networking.k8s.io/gateway-name`, `.../gateway-class-name` and `gateway.istio.io/managed`
sit in the **trailing** `strdict`, so istiod wins those — which is why the Deployment selector and
the ownership model hold. But `sidecar.istio.io/inject: "false"` is in the **leading** one (`:62`),
so a Gateway carrying `sidecar.istio.io/inject: "true"` puts that label on its own proxy pod
template, and `service.istio.io/canonical-name` / `-revision` can be replaced the same way. For
annotations (`:51-58`) the user map is also first, and only `istio.io/rev` plus the three
`prometheus.io/*` keys are asserted after it — so every other annotation arrives on the pod istiod
created, including the ones the sidecar injector acts on (`proxy.istio.io/config`,
`sidecar.istio.io/proxyImage`, `inject.istio.io/*`).

**Limits, checked.** `DeploymentController.apply` pins the namespace to the Gateway's own
(`deploymentcontroller.go:801-804`), rejects any object name that is not one of the expected names
or prefixed with the Gateway's name (`:806-814`), and restricts kinds to a fixed set (`:794-798`).
`TemplateInput` is built from the **Gateway** object alone (`:435-442`:
`extractInfrastructureLabels(gw)`, `extractInfrastructureAnnotations(gw)`) — a ListenerSet
contributes listeners, never metadata, so a tenant cannot reach a shared Gateway's pod template
this way. No RBAC escalation, no cross-tenant write: the user is relabelling the proxy that serves
their own traffic.

**Impact, and what I did not run.** The consequence I'd expect is a second istio-proxy injected
into the gateway pod in an injection-enabled namespace — which is what `inject: "false"` is *for* —
on a pod whose annotations already name an arbitrary image and bootstrap. I did **not** run this,
and I have not confirmed the injector's precedence for Deployment-created pods in this tree; that
is webhook behaviour, outside the files I audited. What is verified is narrower and still enough to
file: istiod writes user-controlled metadata into a pod template it owns, uses it to override its
own guard rail, and protects four keys where the set it depends on is larger. The mismatch shows in
the code's own intent — `omit` exists and so does the `gateway.networking.k8s.io/` skip, so someone
decided filtering was needed and stopped at the keys that had already broken something.

**Fix**: invert it. Render user metadata first and re-assert *every* key istiod owns afterwards
(`sidecar.istio.io/inject`, `service.istio.io/canonical-*`, anything the injector or istio-agent
reads), or allow-list by prefix. A denylist that has to grow to the size of the injector's
annotation set will not stay correct.

---

## 7. `apply`'s upgrade shim dereferences the rendered pod template through unchecked type assertions — **Medium** (crash)

**Where**: `pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go:835-844`.

**The code.** Right before the patch is issued, a shim preserves the pre-1.24 selector on upgraded
clusters:

```go
835		// Because in 1.24 we removed old label "istio.io/gateway-name", in order to not mutate the deployment.spec.Selector during upgrade.
836		// we always use the old `selector` value
837		if gvr.Resource == "deployments" {
838			deployment := d.deployments.Get(us.GetName(), us.GetNamespace())
839			if deployment != nil && deployment.Spec.Selector.MatchLabels["istio.io/gateway-name"] != "" {
840				us.Object["spec"].(map[string]any)["selector"] = deployment.Spec.Selector
841				us.Object["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["labels"].(map[string]any)["istio.io/gateway-name"] = deployment.Spec.Template.ObjectMeta.Labels["istio.io/gateway-name"]
842			}
843		}
```

Line 841 is a four-deep chain of unchecked assertions against the *rendered* object: `spec` →
`template` → `metadata` → `labels`. Any of them absent, or present as a non-map (a `labels:` that
renders to `null`, which `toJsonMap` can produce — `template.go:364-370` marshals `mergeMaps()` of
no maps to the JSON `null`), makes the assertion fail and panic.

**Why a panic here is not contained.** `DeploymentController` reconciles on `controllers.Queue`
(`deploymentcontroller.go:95`, `:162`), and `Queue.processNextItem` calls `q.workFn(key)` with no
`recover()` (`pkg/kube/controllers/queue.go:180-186`). The only crash handler in the neighbourhood
is `pkg/kube/krt/processor.go:202`'s `defer utilruntime.HandleCrash()`, which serves krt
processors, not this queue — and nothing in this repo sets `utilruntime.ReallyCrash = false` (grep
finds no reference to the symbol), so even that path does not swallow a panic. So this is not
"one Gateway fails to provision"; it is istiod exits.

**How it is reached — and its honest limits.** Two conditions must both hold: the existing
Deployment must still carry the legacy `istio.io/gateway-name` selector label (an upgrade from
≤1.24, which is exactly what the comment describes), **and** the rendered template must lack a pod
template label map. The shipped `kube-gateway.yaml` always emits labels, so this needs a custom
gateway template supplied through GatewayClass parameters. That makes it an operator-authored-input
bug, not a tenant-facing one, which is why it is Medium and not High. But the input is unvalidated
before line 841 — the same function validates kind, namespace and name and then trusts the body —
and the failure mode is a control-plane crash loop that survives restarts, because the reconcile is
re-triggered by the object state that produced it. Read, not executed; I did not build a cluster
with a custom template to prove the panic.

**Fix**: read the value with `unstructured.NestedMap`/`NestedString` and return an error, or gate
the whole shim on `NestedString(us.Object, "spec", "template", "metadata", "labels",
"istio.io/gateway-name")` succeeding. A `.(map[string]any)` chain on rendered input is exactly the
shape that turns a chart typo into an istiod outage.

---

## 8. A template overlay can change the **kind** of the object istiod creates — **Medium / High**

**Who can hit it**: any namespace allowed to create a `Gateway` and a `ConfigMap` in its own namespace.
The overlay input is namespaced and user-owned by design; the guard around it does not cover identity
by kind.

The chain, all in `deploymentcontroller.go`:

1. `render` takes two overlays: the GatewayClass defaults ConfigMap in the istio namespace
   (`:606-612`, admin-owned), and the Gateway's `infrastructure.parametersRef` (`:613-623`). The
   second is the tenant's: `fetchParameters` (`:759-771`) deliberately **ignores `pr.Namespace`** and
   pins `Namespace: gw.Namespace` (`:764`), so the ConfigMap is same-namespace — correct, and the
   reason this is a namespaced attack rather than a cross-namespace read.
2. Its `Data` is applied to every rendered object as a strategic-merge patch (`applyOverlay`,
   `:675-754`). The only validation of the ConfigMap is that its keys are among the five overlay keys
   (`:709-713`). The *values* are arbitrary patches.
3. The post-patch guard (`:729-751`) exists to stop a patch changing what the object *is*: it compares
   `ik.ObjectMeta` against `finalIK.ObjectMeta` field by field — name, generateName, namespace, UID,
   resourceVersion, generation, both timestamps, ownerRefs, finalizers, managedFields — and returns
   `illegal metadata change`. **`TypeMeta` is not in the comparison**, even though the same function
   parsed it at `:676-684` to pick the typed struct. `kind` and `apiVersion` are identity, and neither
   is checked.
4. Nothing downstream notices. Strategic merge takes the patch value for a top-level scalar —
   apimachinery v0.37.1 `mergeMap`: not-in-original `:1375-1387`, type mismatch `:1390-1401`, same-type
   non-map/non-list `default: original[k] = patchV` (`patch.go:1426-1427`). And `apply()`'s own
   safeguards (`:794-814`) re-check kind against an allow-list that **contains `DaemonSet`**
   (`:795`), plus the namespace and name pins the patch does not touch.

**Evidence — executed.** The two patch helpers and the guard copied verbatim, run against a
chart-shaped Deployment:

```
--- benign overlay (control) ---
  original: apiVersion="apps/v1" kind="Deployment"
  after overlay: apiVersion="apps/v1" kind="Deployment"
  identity guard (metadata only) passes: true
--- overlay that sets kind/apiVersion ---
  after overlay: apiVersion="apps/v1" kind="DaemonSet"
  identity guard (metadata only) passes: true
  container "istio-proxy" image="attacker.example/evil:latest"
```

The guard passes and the object is a DaemonSet. Where that lands depends on istiod's own RBAC:

- `canManage` resolves the GVR in `d.clients` (`:867-874`); the wiring registers Service, Deployment,
  ServiceAccount, HPA and PDB (`:181-215`) — **no DaemonSet** — so it takes the `if !f` branch and
  returns `true, ""`, whose comment is explicit: "We won't be able to protect against overwrites
  though". Then `d.patcher(gvr, …)` server-side-applies it (`:851`).
- **If istiod can write `apps/daemonsets`**, a tenant holding only Gateway + ConfigMap write gets a
  DaemonSet whose pod spec they authored — `hostNetwork`, `containers[].image`, `command`, the pod
  template's `serviceAccountName` are all overlay-controlled, which is what the overlay feature is
  *for* — created by istiod, so beyond the tenant's own RBAC, and on every node in the cluster. The
  Deployment-only fields a DaemonSet schema lacks are removable in the same patch (`strategy: null`
  deletes the key, `patch.go:1368-1373`), so the payload is constructible.
- **If istiod cannot** — and in this tree it cannot: `grep -rn daemonsets manifests/charts/` hits only
  `istio-cni` — the API server rejects the patch and `apply` returns `apply failed` (`:463-465`). Since
  that is a hard `return` out of the apply loop, **every object after it is skipped too** — the
  Gateway keeps whatever it had and never gets the rest — and none of it reaches Gateway status, the
  same silence as finding 1b. (The render-time rejections next door, `:456-461`, are worse still:
  "Just log error, we do not need to retry since rendering errors are not ephemeral", `return nil`.)

Two details say the kind row and the guard were not written together: the allow-list comment reads
"only allow the 5 kinds defined in kube-gateway.yaml" while the set lists six (`:792-795`), and the
codebase has no non-overlay path to a DaemonSet at all (`grep -rn "kind: DaemonSet"
manifests/charts/istio-control/istio-discovery/files/` → no hit), so the DaemonSet entry is reachable
*only* through this hole — and `canManage` can never protect it.

**Fix**: compare `ik.TypeMeta == finalIK.TypeMeta` in the existing guard, or reject patches that carry
`apiVersion`/`kind` — `applyOverlay` holds the patch map at `:718`, so either is ~3 lines. Then make
`apply()` require the applied kind to equal the kind the template rendered, and either give DaemonSet a
cache-backed client or drop it from `allowedKinds` so `canManage` is never in "unknown GVR, allow it
anyway" for a kind that starts pods. A test: an overlay containing `kind: DaemonSet` must fail with
`illegal metadata change`.

---

## 9. `BackendTLSPolicy.sectionName` is thrown away for Service targets — **Medium**

`agentgateway/policy_collection.go:170-186`, Service branch of the target switch (condensed — `…`
marks the elided loop body, the rest is verbatim):

```go
			if sn := target.SectionName; sn != nil {
				_, convErr := strconv.Atoi(string(*sn))   // :172 — the number is discarded
				if convErr != nil {
					// Named port — look up the actual port number
					svc := ptr.Flatten(krt.FetchOne(krtctx, inputs.Services, ...))
					if svc != nil { for _, p := range svc.Spec.Ports { if p.Name == string(*sn) { … svcTarget.Port = &port } } }
				}
			}
```

`Atoi` is used only to decide *whether* to do a named lookup. When it succeeds — `sectionName: "8443"`,
the plain numeric form the field exists for — the `if` body is skipped and `svcTarget.Port` is never
set. The target was built as `{Namespace, Hostname}` (`:166-169`) and `Port` is proto3 `optional`
(`*uint32`, `resource.pb.go:10465`), so unset means the policy targets the Service **without a port
restriction**: TLS applies to every port of the backend.

The named-port path fails the same way from the other side: `svc == nil` (Service not created yet, or
not yet synced — ordinary when a policy is applied alongside its Service) or no port with that name
(typo) leaves `Port` nil. Both degrade "one port" into "all ports" with `Accepted` left true — nothing
in either path sets a condition, unlike the unsupported-input cases elsewhere in the file (both in
`getBackendTLSCACert`, `:307-312`, `:321-327`).

Conflict detection cannot see the overlap either: `btlsTargetEqual` (`:403-408`) compares the raw
sectionName *strings* (`ptr.Equal(a.SectionName, b.SectionName)`), so `"8443"` ≠ absent is "different
target", no conflict; both policies are then emitted with distinct keys (`:244-247`, keyed by policy
name) and both targets cover the same backend. Which one the data plane honours is agentgateway's
choice, not istiod's.

Three comparisons make the intent unambiguous:

- the InferencePool branch of the same switch *does* use its parse result (`:194-198`) — and discards
  its error the same way (`parsed, _ := strconv.Atoi`), so a non-numeric sectionName there yields
  `Port = &0`, a target matching no real port;
- the older controller keeps the name and resolves later (`gateway/backend_policies.go:204-212`,
  "Port-specific TLS setting", `Number: 0 // Will be resolved later`), so there a bad name matches
  nothing rather than everything. Same feature, two behaviours in one repo;
- `policy_collection_test.go:71` is the only `SectionName` in any test in the package (two matching
  lines in `policy_collection_test.go`, `:65` and `:71`, none in the other five test files), and it
  uses the named form (`"https"`, with `Kind: "Service"` at `:68`). No numeric case — consistent with
  the numeric branch never having worked.

**User-visible**: pinning backend TLS to one port applies it to the whole Service, so a plaintext port
on the same Service starts getting CA and `validation.hostname` verification and fails; and a
port-specific policy silently competes with a service-wide one. Fix: `if port, err :=
strconv.Atoi(*sn); err == nil { svcTarget.Port = &port }`, and when a named port cannot be resolved
report it (`Accepted=False`) instead of widening; in the InferencePool branch propagate the `Atoi`
error instead of emitting port 0.

---

## 10. Gateway backend client certificate silently dropped — two ways — **Medium**

Gateway API v1.7 `Gateway.spec.tls.backend.clientCertificateRef` (`gateway_types.go:642-667`) is
validated in `agentgateway/listener.go:399-428`: `buildSecretReference` then an explicit grant check
(`:417-426`, `AgwSecretAllowed` → `GatewayReasonRefNotPermitted`). Its doc comment closes with "the
certificate itself is wired into backend TLS policies separately (see BackendTLSPolicyCollection)".
The consumer drops it in two places (`policy_collection.go:221-242`):

1. **Cross-namespace refs are ignored even with the grant the validator required.** `:226` is
   `if clientRef.Namespace == nil && (clientRef.Kind == nil || *clientRef.Kind == "Secret")`. Gateway
   API allows a cross-namespace ref once a ReferenceGrant permits it ("It refers to a resource in
   another namespace UNLESS there is a ReferenceGrant in the target namespace that allows the
   certificate to be attached", `gateway_types.go:654-657`), and `listener.go:417-426` is the half that
   checks the grant — so a ref that names a namespace *and* has a grant is accepted, then never reaches
   `res.Cert`/`res.Key` (`:233-238`), with no condition set anywhere. `listener.go` says permitted, the
   Gateway reads `Programmed=True`, and the certificate is never sent. There is no spec clause excusing
   that; it is the same "status and data plane disagree" shape as finding 2.

   The non-`Secret` kinds are a weaker version of the same silence: gateway-api marks them "Support:
   Implementation-specific" (`:664-665`), so declining to implement one is legitimate — but istiod
   resolves nothing and says nothing, and the field's own validity rule covers it: "It refers to a
   resource that cannot be resolved … the `ResolvedRefs` condition on the Gateway MUST be set to False
   with the Reason `InvalidClientCertificateRef`" (`:648-652`).
2. **The second Gateway to use a backend kills the certificate for both.** The lookup is gated on
   `if uniqueGateways.Len() == 1` (`:221`), and `res` is built once *before* the per-gateway emit loop
   (`:262-275`). `uniqueGateways` is filled from `ancestorIndex` (`:145-149`), whose producer is a
   gateway × backend cross product per route (`buildAncestorPairs`, `:580-588`), with gateway
   namespaces taken from each parentRef (`:542-546`) and waypoint gateways folded in (`:554-578`) — so
   two Gateways, in one namespace or two, is enough. The moment any other Gateway — typically another
   team's — routes to the same Service, neither Gateway's client certificate is attached, with no status
   anywhere. Team B adds a Gateway, team A's backend mTLS handshakes start failing.

**Fix**: move the cert resolution inside the gateway loop and take it from that gateway's own ref — the
emit already scopes an `AgwResource` per gateway (`:265-268`), so the data is already there. For the
namespace case, honour the ref the validator authorized (same `AgwSecretAllowed` call) or set a
condition saying it is unsupported; do not accept it in status and drop it in the data plane.

---

## Checked and found correct

Stated only for what I re-read in this pass, so the coverage is auditable:

- **Cross-namespace certificate refs are authorized before resolution** (`conversion.go:2457-2471`):
  `!sameNamespace` → `grants.SecretAllowed(...)` → `continue` on denial, and the comment names CWE-203
  as the reason for the ordering. `buildSecretReference` is only reached once the grant passes, so a
  denied ref reveals nothing about whether the Secret exists. `validateBackendClientCertificateRef`
  (`:2323-2380`) and the CA path (`:2490-2500`) do the same. Finding 2 is about what happens *after*
  authorization succeeds, not to authorization.
- **A grant denial cannot route traffic anyway.** `buildDestination` returns
  `&istio.Destination{}` — empty host — together with the error (`conversion.go:1199-1201`,
  `:1222`, `:1231`, `:1244`, `:1296`, `:1303`, `:1307`), and `buildHTTPDestination` deliberately
  appends it and keeps going (`:1059-1069`, "we will gracefully drop invalid backends"). I chased
  that "keep going" looking for a grant bypass and there isn't one: the appended destination has no
  host, so it cannot reach another namespace's Service. (The one case that returns a *live*
  destination alongside an error is `:1234-1249`, XBackend — a not-found hostname there does get a
  weighted cluster, which is the documented graceful-degradation behaviour, not a policy bypass.)
- **Every-backend-`weight: 0` is handled on all four route kinds**: HTTP via
  `DirectResponse{Status: 500}` (`conversion.go:230-235`), gRPC via `:325-327`, TCP and TLS via the
  `internal.cluster.local:65535` sink (`:887-900`, `:911-924`). Weight-0 backends are dropped before
  weights are read (`:1034-1037`), and `weights`/`action` are built in lockstep so `weights[i]` at
  `:1069` cannot go out of range.
- **Header and path regexes are passed through unanchored-wrapped on purpose** (`:1636-1639`,
  `:1664-1667`): Gateway API's `RegularExpression` header match is a full-string match ("contiguous
  with the beginning and end"), and Istio's `StringMatch.Regex` is too, so no wrapping is needed. I
  checked this because a missing wrap here is a classic silent-mismatch bug; it does not apply.
- **`agentgateway`'s route-attachment namespace check is not skippable.** `ReferenceAllowed`
  (`parentref.go:134-172`) encodes the namespace inside the hostname string and skips the whole
  block when `parent.Hostnames` is empty — which looked like a same/All bypass for wildcard
  listeners. It isn't: `buildHostnameMatch` (`listener.go:215-237`) defaults the hostname to `*`
  and always emits `ns/hostname` for every namespace returned by `namespacesFromSelector`, falling
  back to `~/hostname` ("match nothing") rather than an empty list. Unmatched `from` values yield
  `*` only after `from: All`/`nil` are handled (`:247-257`).
- **The provisioned objects cannot escape their Gateway — namespace and name**:
  namespace pin (`deploymentcontroller.go:801-804`) and name pin (`:806-814`) hold against an
  overlay, and `canManage` refuses to overwrite an existing object that lacks the managed-by label
  (`:867-883`) — *for the five kinds it has a client for*. An earlier version of this bullet also
  claimed the kind allow-list kept an overlay inside its lane; it does not, see finding 8.

- **`NamespaceAcceptedByAllowListeners`** (`gatewaycommon/gateway_utils.go:84-120`) is the tenant
  isolation boundary for ListenerSet attachment. Reading it branch by branch: `allowedListeners` or
  `namespaces` absent → deny (`:87-89`); `from: All` → allow; `from: Same` → compares against
  `parent.Namespace`, not the caller's namespace (`:95-96`); `from: None` → deny; an unknown `from`
  value → deny (`:101-103`); `from: Selector` **or `from` omitted** (`:91`, `:99`) → the selector
  alone decides, with nil selector (`:106-108`), unparseable selector (`:110-113`) and a namespace
  missing from cache (`:114-118`) all denying. So `from` omitted is *not* a deny: it behaves as
  `from: Selector`. That is still bounded — the selector is the Gateway admin's own — but it is the
  one path where the default comes from the absence of a field rather than from the code, and it is
  why this bullet used to be wrong here. `NamespacesFromSelector` has an empty case body (the
  `// Fallthrough` comment is decorative — Go does not fall through) and correctly drops to the
  selector check, while
  an unknown `from` hits `default: return false`. One implementation is shared by all four call
  sites (`deploymentcontroller.go:401`, `gateway_collection.go:139`,
  `agentgateway/gateway_collection.go:243`, `listener_conflict_collection.go:100`), so there is no
  second copy to drift.
- **Grant-before-resolve ordering.** `buildTLS` authorizes a cross-namespace `certificateRef`
  (`conversion.go:2459-2470`) using a resource name built without reading the Secret, then resolves
  it; `caCertificateResourceName` (`:2595-2604`) does the same for CA refs and its comment states the
  CWE-203 intent. The authorized namespace and the resolved namespace agree: `:2454` and `:2564`
  both use `ptr.OrDefault((*string)(ref.Namespace), <referrer namespace>)`, and `:2588` builds the
  credential name from that same namespace — so there is no gap between what is authorized and what
  is used.
- **`ReferenceGrants.SecretAllowed`** (`gatewaycommon/references.go:212-233`) is index-backed
  (`krt.FetchOrList(ctx, refs.Collection, krt.FilterIndex(refs.Index, pair))`) and, unlike `Fetch`,
  tolerates the `nil` context `gateway/controller.go:632` passes — the synchronous
  `PushContext.SecretAllowed` caller has no handler context to give it. `to.Namespace` is pinned to
  the grant's own namespace (`:151`) and unknown `from`/`to` kinds are skipped rather than accepted
  (`:145-147`, `:158-160`), both fail-closed. A malformed resource name returns `false` (`:213-217`).
- **Service port naming, partially** (`deploymentcontroller.go:926-953`):
  `slices.Clone` before `SortFunc` (`:918`) avoids sorting the caller's slice in place; the sort
  key (`:919-923`) is total, so listener-set ordering does not flip a name between reconciles; and
  `uniquePortName` cannot emit a name *longer* than 63 characters — the invariant the Service
  validator enforces as a DNS-1123 label (`ValidateDNS1123Label(sp.Name, …)` inside
  `validateServicePort`) and the whole reason the helper exists. Executed control case: 63 listeners on
  distinct ports plus one ListenerSet listener → 64 Service ports, no duplicate names, none over 63
  characters. What it does not guarantee: the dedup does not see the status port (finding 1b), and the
  *short*-end bound is unguarded (finding 4). Narrower than the "checked and correct" it replaced.
- **`parametersRef` cannot reach another namespace's ConfigMap** (`deploymentcontroller.go:759-771`):
  `fetchParameters` takes the kind/group check first (`:762`, `:768`) and then **ignores the
  user-supplied `pr.Namespace`**, returning `Namespace: gw.Namespace` (`:764`). I looked specifically
  because a cross-namespace `parametersRef` would be a ConfigMap-disclosure primitive — istiod reads
  it with cluster-wide permissions and merges its contents into an object the requester can read — and
  there isn't one. The *content* side of the same path is finding 8.
- **`BackendTLSPolicy` conflict detection is namespace-scoped** (`agentgateway/policy_collection.go`):
  the target index key is `o.Namespace/e.Kind/e.Name` (`:80`) and the lookup key matches it (`:139`),
  so two tenants each holding a `BackendTLSPolicy` for their own `foo` service do not mark each other
  conflicted. The premise is gateway-api's own: `backendtlspolicy_types.go:124` states "Namespace is not
  checked because targetRefs only supports same-namespace targets" — which is only safe if the key is
  namespace-scoped, as it is here.
  `btlsComparePolicy` (`:385-401`) breaks ties on creationTimestamp, then namespace, then name — a
  total order, so exactly one policy wins.
- **`resolveGatewayBackendTLS` grant-checks before it is happy** (`agentgateway/listener.go:399-428`):
  `buildSecretReference` then `tlsRes.Source.Namespace != namespace && !AgwSecretAllowed(...)` →
  `GatewayReasonRefNotPermitted` (`:417-426`). The authorization itself is right; finding 10 is that
  the consumer one file over never uses what was authorized.

## Not audited

`gateway/inferencepool_collection.go`, `gateway/conditions.go`, `gateway/supported_features.go`,
`gateway/controller.go` beyond `SecretAllowed` and `HasSynced`, `gatewaycommon/context.go` and
`gatewaycommon/classinfo.go`. In `agentgateway/` I read `parentref.go` (`ReferenceAllowed`,
`extractParentReferenceInfo`), `listener.go` (`buildHostnameMatch`, `namespacesFromSelector`,
`resolveGatewayBackendTLS`), the `AgwParentInfo` construction at `gateway_collection.go:296` and
`:492`, `gatewayclass.go`, and the `BackendTLSPolicy` path of `policy_collection.go` (`:71-408`)
— findings 9 and 10; the policy file's remaining input types and the other ~8k lines of that package
(`agw.go`, `routes.go`, `route_collections.go`, `inferencepool_collection.go`,
`references_collection.go`) are unaudited, which matters precisely because it is new code.
`gateway/backend_policies.go` moved from "not audited" to "partly read" while chasing finding 9 —
enough of the port/section resolution (`:188-232`) to compare it with the agentgateway path, not
enough of its status handling to make claims. Also un-audited here:
`pkg/kube/krt` itself, apart from `fetch.go`/`collection.go` where the findings above depend on them.

**One lead I did not file, and why.** `agentgateway.ReferenceAllowed` checks only that a Service
parent exists (`parentref.go:93-102`), whereas the older controller it derives from also requires the
parentRef to select a port on that Service (`gateway/conversion.go:685-690`, `servicePortSelected`)
before accepting; nothing in `agentgateway/` references `servicePortSelected` at all (grep finds no
hit). If nothing downstream compensates, a route whose `parentRef` names a port the Service does not
have would read `Accepted=True` while producing no config — a status that lies, which is the class of
bug users actually chase. I did not file it: I have not traced where agentgateway resolves Service
parents into listeners, so I cannot yet say the config is wrong rather than merely described
imprecisely, and I will not record a user-visible symptom I have not confirmed. It is where I would
start next.

## Handling

Findings 1, 2 and 8 are security-shaped — a namespace-scoped resource wedging a shared Gateway's
provisioning; a Gateway silently serving a different identity than the certificate it references while
its status reads healthy; and a namespaced `parametersRef` overlay escaping the guard that is supposed
to pin what the provisioned object *is*, which becomes privilege escalation wherever istiod is allowed
to write DaemonSets. `BUGS-AND-FEATURE-REQUESTS.md` is explicit that security
vulnerabilities must not be filed publicly, so: track 1 (with 1b), 2 and 4 as private security issues
before any of this text becomes public, check upstream for existing reports, and merge this document
only once the fixes exist. Findings 3 and 5 are ordinary bugs and can be filed openly.

Triage order follows reachability, which is what the second pass changed: **1b first** (a listener on
`15021` in an ordinary namespaced Gateway — no delegation, no skew), then **8** (the guard fix is three
lines and it is the only finding here that lets a namespace user reach beyond their own RBAC), then
**2** (a Gateway serving an identity other than the one it advertises), then **9** (numeric
`sectionName` is silently wrong for *every* user of that field, and the fix is four lines), then **10**,
then 1a as CRD-skew hardening, then 3 and 5 as ordinary bugs. A kind-cluster run is still what closes 1 and 1b: the harness proves istiod *emits* the bad
Service; only an API server proves it refuses to store one. Patches stay small — seed `portNums` with
the status port, call `ListenerEntryPortNumber` at `:406`, index-not-count in `buildTLS` — each ~10
lines plus a case in `deploymentcontroller_test.go` / `conversion_test.go`, which cover neither
`15021` nor the zero port.
