# Kubernetes-Ressourcen-Explorer (Phase 2, Schritt 3)

Ergänzt [ARCHITECTURE.md](ARCHITECTURE.md) 5.2 und [SECURITY.md](SECURITY.md) 4.5/4.6/4.9.

## Bausteine

| Paket | Aufgabe |
|---|---|
| `panel/internal/k8s/informers` | `Manager`: ein `dynamicinformer` pro (Cluster, Ressource) mit der Hintergrund-Identität (`BackgroundConfig`, nur lesend), Referenzzählung, Abbau nach `idle_timeout` ohne Abonnenten; Nodes, Namespaces, Events und Pods laufen immer (`always_on`). `Discovery`: API-Ressourcen (inkl. CRDs) pro Cluster, gecacht. `AccessChecker`: `SelfSubjectAccessReview` impersoniert als handelnder Benutzer, kurz gecacht. `secrets.go`: Secrets nie im Cache, Lesen auf Anfrage impersoniert, Werte maskiert. |
| `panel/internal/k8sresourcesapi` | Connect-Handler von `K8sResourceService` (`proto/zenitdeck/api/v1/k8sresources.proto`) und die Exec-Sitzungsquelle (`ExecOpener`) für das Web-Terminal. |

## Identitäten

- **Lesen für Benutzer** (List, Get, Logs, Secrets): immer impersoniert (`UserConfig`), Kubernetes-RBAC entscheidet.
- **Live-Ansichten** (`WatchResources`, `ListEvents`): aus dem gemeinsamen Cache (Hintergrund-Identität). Vor dem Abonnieren prüft ein `SelfSubjectAccessReview` (impersoniert) `list` und `watch` auf Ressource + Namespace; offene Watches werden alle `watch_access_recheck` erneut geprüft und enden mit `permission_denied`, sobald RBAC sie nicht mehr erlaubt.
- **Schreiben** (Apply, Delete, Scale, Restart, Exec): immer impersoniert. Cluster im Agent-Modus `readonly` lehnen Schreibzugriffe bereits im Panel ab.
- Cluster-Agents im Modus `readonly` verweigern jeden POST, auch `SelfSubjectAccessReview`. Für `get`/`list`/`watch` prüft der `AccessChecker` dann mit einem impersonierten GET (`limit=1`).

## Secrets

- Werden nie gecacht und nie beobachtet (`WatchResources` → `failed_precondition`).
- List/Get nur ab Rolle Operator; `data`, `stringData` und die Annotation `kubectl.kubernetes.io/last-applied-configuration` werden durch `********` ersetzt, die Schlüssel bleiben sichtbar.
- `RevealSecret`: Operator + frische 2FA (`reveal_fresh_mfa`), auditiert (`k8s.secret.reveal`, Schlüssel ohne Wert). Ohne erfolgreichen Audit-Eintrag kein Klartext.

## Gefährliche Aktionen

- Löschen cluster-weiter Objekte (Namespaces, Nodes, CRDs, …) erfordert `confirm_name`; Namespaces zusätzlich frische 2FA.
- Jede schreibende RPC wird mit Cluster, Gruppe/Version/Ressource, Namespace, Name, Verb, `dry_run` und Ergebnis auditiert (`k8s.resource.apply|delete|scale`, `k8s.workload.restart`, `k8s.pod.exec`); Apply schreibt einen Eintrag pro Objekt.

## Exec in Pods

Zweite Instanz von `terminal.WSHandler` (Pfad `exec.websocket_path`, Standard `/ws/k8s-exec`) mit eigenem Ticket-Speicher und `ExecOpener` als Sitzungsquelle: gleiches WebSocket-Protokoll, gleiche Origin-/Cookie-/Ticket-Prüfung, Idle-/Maximaldauer, Sitzungs-Recheck, Aufzeichnung (`terminal_sessions`, Servername `k8s:<cluster>/<namespace>/<pod>`, Container als Login-Benutzer) und Start-/Ende-Audit. `CreateExecTicket` prüft Rolle (`exec.min_role`, Standard Operator), frische 2FA, `create pods/exec` per `SelfSubjectAccessReview` und den Container; der Befehl ist ein Argument-Array (keine Shell, keine Steuerzeichen).

## Konfiguration

`panel.json`:

```json
{
  "kubernetes_informers": {
    "idle_timeout": "5m", "sweep_interval": "30s", "sync_timeout": "30s",
    "subscriber_buffer": 1024, "max_informers_per_cluster": 64, "max_subscribers": 4096,
    "always_on": [{"version": "v1", "resource": "nodes"}, {"version": "v1", "resource": "namespaces"},
                  {"version": "v1", "resource": "events"}, {"version": "v1", "resource": "pods"}],
    "discovery_ttl": "5m", "discovery_min_refresh": "10s",
    "access_cache_ttl": "30s", "access_cache_max_entries": 10000, "request_timeout": "15s"
  },
  "kubernetes_resources": {
    "default_list_limit": 200, "max_list_limit": 1000, "max_response_bytes": 67108864,
    "request_timeout": "30s", "max_apply_bytes": 1048576, "max_apply_documents": 50,
    "field_manager": "zenitdeck", "max_scale_replicas": 1000, "watch_access_recheck": "1m",
    "default_tail_lines": 500, "max_tail_lines": 10000, "max_log_bytes": 16777216, "log_chunk_bytes": 32768,
    "max_events": 500, "reveal_fresh_mfa": true, "strip_managed_fields": true,
    "exec": {"enabled": true, "min_role": "operator", "fresh_mfa": true, "default_command": ["/bin/sh"],
             "max_command_args": 32, "max_arg_bytes": 1024, "websocket_path": "/ws/k8s-exec",
             "max_pending_targets": 1024, "target_ttl": "90s"}
  }
}
```

## Tests

- Table-driven Unit-Tests mit Fake-Clients (`dynamic/fake`, `kubernetes/fake`, `discovery/fake`): Referenzzählung und Abbau, Filter, langsame Abonnenten, SSAR-Gating inkl. Cache und readonly-Fallback, Secret-Maskierung, Apply/Delete/Scale/Restart, Rollen, Table-API über einen Fake-API-Server, Exec Ende-zu-Ende über `terminal.WSHandler`.
- `TestK3sInformersAccessAndDiscovery` (k3s per testcontainers; wird übersprungen, wenn Docker oder das Image nicht verfügbar ist): echte RBAC-Antworten für impersonierte Benutzer, Discovery inkl. CRDs, Live-Watch.
