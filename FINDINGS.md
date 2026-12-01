# Istiod — Gateway API controller: bugs & security findings

Scope: `pilot/pkg/config/kube/gateway/` and `pilot/pkg/config/kube/gatewaycommon/` (istiod's
Gateway API translation and gateway-provisioning path), plus the `kube-gateway` chart template and
the `krt` helpers they call.

**Method / trust level.** Every line quoted below was re-read directly out of the working tree in
this pass (`awk`/`grep` dumps of the file contents at the stated line numbers), at
`395d811050` on `master`. An earlier draft of this report was produced from notes that turned out to be
partly fabricated — a helper and a file that do not exist in this checkout, and a
`SecretAllowed` signature that does not match the code — and the automated review caught it. That
draft is gone; nothing below is carried over from it. Each finding cites the call chain that makes
it reachable. **Nothing here was executed — there is no test run or reproduction behind these
claims**, so the failure modes are argued from the code, not observed.

| # | Severity | Where | Summary |
|---|----------|-------|---------|
| 1 | **High** | `gatewaycommon/deploymentcontroller.go:407` → `:927` | A ListenerSet listener with no `port` puts `port: 0` in the managed gateway's Service; the Service patch is rejected and provisioning for that Gateway wedges permanently |
| 2 | **Medium** | `gateway/conversion.go:2450-2488` | Index/count mix-up makes a TLS listener silently drop the one valid certificate, and the error is swallowed so status reports the listener healthy |
| 3 | **Medium** | `gateway/conversion.go:1902,1905` | `*l.TLS.Mode` dereferenced without a nil check in a `krt` collection; every other site in the repo nil-checks it |
| 4 | **Low** | `gatewaycommon/gatewayclass.go:95-104` | The "a conflict is not really an error" branch returns the conflict anyway |

---

## 1. A port-less ListenerSet listener wedges gateway provisioning — **High**

**Where**
- `pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go:397-411, 425`
- `pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go:926-943` (`extractServicePorts`)
- `pilot/pkg/config/kube/gatewaycommon/gateway_utils.go:139-157`
- `manifests/charts/istio-control/istio-discovery/files/kube-gateway.yaml:346-354`

**The chain**

`ListenerEntry.Port` is optional: HTTP/HTTPS listeners may omit it. The helper that encodes that
rule is `ListenerEntryPortNumber`:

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

Everything that consumes a ListenerSet listener calls it — the kube-gateway data plane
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

`0` is not in `portNums` (seeded only with `15021` at line 915), so it is emitted verbatim, and the
API server rejects `port: 0` — `apply()` then fails and the caller aborts the whole document set on
the first error:

```go
// deploymentcontroller.go:462-466
for _, t := range rendered {
    if err := d.apply(gi.Controller, t, input); err != nil {
        return fmt.Errorf("apply failed: %v", err)
    }
}
```

`Reconcile` propagates that to the workqueue, so it retries forever.

**Impact**

`kube-gateway.yaml` renders ServiceAccount, Deployment, **Service**, HPA, PDB in one stream, in that
order. One invalid port in the Service means:

1. The Service is never updated — no `port: 0`, and no port for the listener either, since the
   entry itself is the invalid one.
2. For a port-less HTTP listener the two halves also disagree even if (1) were fixed by skipping the
   entry: the proxy listens on 80 (`ListenerEntryPortNumber`) while the Service publishes nothing on
   80, so the listener can never take traffic. One root cause, two failure modes.
3. `apply` returns on the first failure, so the **HPA and PDB for that Gateway stop being reconciled
   at all** and stay stale indefinitely.
4. Every retry re-applies the ServiceAccount and Deployment — a permanent requeue loop patching two
   live workloads and reloading the API server.
5. Nothing self-heals. The invalid object is a *ListenerSet*, normally owned by a different team than
   the Gateway's; until an admin deletes it, every subsequent change to the Gateway — and to every
   other ListenerSet attached to it — is blocked behind the same failing patch.

That inverts the isolation the ListenerSet feature is built on. The data-plane collector goes out of
its way to report every ListenerSet failure **on the ListenerSet** and keep going —
`gateway/gateway_collection.go:98-150` returns a status for the child object (`ReportUnsupportedListenerSet`,
`ReportNotAllowedListenerSet`, `ReportListenerSetStatus`) rather than failing the parent. The
provisioning path has no such isolation: an invalid child resource breaks its parent, and the tenant
who created it cannot fix the parent, or even undo it themselves without an admin.
Any namespace that may attach ListenerSets (`spec.allowedListeners`, see below) can wedge a shared
gateway.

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

## 3. Unguarded `*l.TLS.Mode` in the east-west listener check — **Medium**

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

## 4. `reconcileClass` returns the conflict it just called "not really an error" — **Low**

**Where** `pilot/pkg/config/kube/gatewaycommon/gatewayclass.go:95-106`

```go
_, err := c.classes.Create(gc)
if err != nil && !kerrors.IsConflict(err) {
    return err
} else if err != nil && kerrors.IsConflict(err) {
    // This is not really an error, just a race condition
    log.Infof("Attempted to create GatewayClass/%v, but it was already created", class)
}
if err != nil {
    return err            // :102-103 — conflicts land here
}
```

`AlreadyExists` is logged as benign and then returned, so the key is requeued. The queue is built
with `controllers.WithMaxAttempts(25)` (`:51`), and that budget is shared with real failures: with
several istiod replicas racing to create the same builtin classes at startup, every loser burns
attempts. Once the budget is gone the item is dropped for good, and nothing re-triggers it — the
event handler at `:56-59` only enqueues objects whose name is already a builtin class, so a class
that was never created generates no event of its own. The result is a cluster silently missing a
builtin GatewayClass until istiod restarts.

**Fix:** `if kerrors.IsConflict(err) { log.Infof(...); return nil }` right after `Create`, and drop
the now-dead `else if`.

---

## Checked and found correct

Stated only for what I re-read in this pass, so the coverage is auditable:

- **`NamespaceAcceptedByAllowListeners`** (`gatewaycommon/gateway_utils.go:84-120`) is the tenant
  isolation boundary for ListenerSet attachment, and it is fail-closed: `allowedListeners` or
  `namespaces` absent → deny; `from` absent, or `Selector` absent, or the namespace missing from
  cache, or an unparseable selector → deny; `Same` compares against `parent.Namespace`, not the
  caller's namespace. `NamespacesFromSelector` has an empty case body (the `// Fallthrough` comment
  is decorative — Go does not fall through) and correctly drops through to the selector check, while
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
- **Service port naming** (`deploymentcontroller.go:926-953`, `uniquePortName` `:961`,
  `sanitizeListenerNameForPort` `:979`): duplicate listener names are disambiguated with the port
  number, and the truncation reserves room for the suffix, so it cannot emit a >63-character port
  name (which would invalidate the whole Service). `slices.Clone` before `SortFunc` (`:918`) avoids
  sorting the caller's slice in place.
- **`apply()` template safeguards** (`deploymentcontroller.go:795-813`): a kind allow-list, exact
  namespace equality and a name-prefix check stand between a namespace-user-controlled
  `parametersRef` ConfigMap and the API server, so a template overlay cannot create other kinds or
  write outside the Gateway's namespace.

## Not audited

`gateway/inferencepool_collection.go`, `gateway/backend_policies.go`, `gateway/conditions.go`,
`gateway/supported_features.go`, `gateway/controller.go` beyond `SecretAllowed` and `HasSynced`,
`gatewaycommon/context.go` and `gatewaycommon/classinfo.go`, and everything under
`pilot/pkg/config/kube/agentgateway/` beyond the three lines cited above. Also un-audited here:
`pkg/kube/krt` itself, apart from `fetch.go`/`collection.go` where the findings above depend on them.

Suggested next step, if this is to go further: findings 1 and 2 are each a ~10-line patch plus a
test, and both are worth a quick upstream check for whether they are already known before
disclosing.
