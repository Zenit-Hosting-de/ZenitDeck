# ZenitDeck – Cluster-Agent

Der Cluster-Agent (`/cluster-agent`, Binary `zenitdeck-cluster-agent`) ist der authentifizierende
Reverse-Proxy vom Panel zur Kubernetes-API eines Clusters (ARCHITECTURE.md 2.3, 4.2, 5;
SECURITY.md 4.2, 4.4, 5.3). Er enthält keine Geschäftslogik: Informer, Apply, Helm, Exec usw. laufen
im Panel mit client-go über den Tunnel.

Dieses Dokument beschreibt, was der Agent zur Laufzeit erwartet. Das Import-YAML selbst rendert das
Panel (Import-Builder); die Anforderungen unten sind dafür verbindlich.

## 1. Ablauf

1. `kubectl apply -f https://<panel>/import/<token>.yaml` legt Namespace, ServiceAccount, RBAC,
   Secret, NetworkPolicy und Deployment an.
2. Der Agent liest `config.json` (aus dem Secret gemountet), liest sein Secret über die API
   (`get`). Enthält es noch keine Identität, erzeugt er einen Ed25519-Schlüssel und registriert sich
   mit `EnrollmentService.Register` (`kind = AGENT_KIND_CLUSTER`, Inventar: Pod-Name, Architektur).
   Die Antwort wird wie beim Node-Agent gegen den gepinnten CA-Fingerprint geprüft (Zertifikat,
   CA-Bundle, von der CA signierter Signaturschlüsselsatz für die `agent_id`).
3. Schlüssel, Zertifikat, CA-Bundle und `identity.json` werden mit **einem** `update` in das eigene
   Secret geschrieben; im selben Update wird `enroll_token` aus `config.json` entfernt. Schlägt das
   Speichern fehl, versucht der Agent es mehrfach (das Token ist bereits verbraucht; danach ist ein
   neuer Import nötig).
4. Danach baut er die mTLS-Verbindung (TLS 1.3, nur die gepinnte CA) zum Agent-Gateway auf
   (`ClusterAgentGatewayService.Control`, Endpoint aus der Registrierung oder `agent_endpoint`):
   `Hello` (Version, Kubernetes-Version, Node-Anzahl, Modus, `cluster_id`, Health) → `Welcome`
   (Agent-ID, Panel-Zeit, Heartbeat-Intervall, signierter Schlüsselsatz) → `Heartbeat` mit Health
   (API-Server erreichbar, Version, Nodes gesamt/Ready). Zertifikatserneuerung ab 2/3 der Laufzeit
   per `CertificateRequest`/`CertificateRenewal` (neues Zertifikat wird im Secret gespeichert, dann
   sofortiger Reconnect), Schlüsselrotation per `SigningKeysUpdate` (nur mit bereits vertrautem
   Schlüssel signiert, Rollback-Schutz über `signing_keys_issued_at`).

## 2. Tunnel (`K8S_TUNNEL`)

Protokoll: `proto/zenitdeck/clusteragent/v1/clusteragent.proto`.

1. Das Panel sendet pro HTTP-Request `TunnelOpen{stream_id, SignedTunnelHeader}` auf dem Steuer-Stream.
2. Der Agent prüft den Header (`cluster-agent/internal/tunnelauth`):
   - Ed25519-Signatur mit einem der Aktions-Signaturschlüssel (`proto/security.VerifyTunnelHeader`;
     signiert wird `"\x00zenitdeck.clusteragent.v1.TunnelHeader\x00" || payload`, damit Header- und
     Aktionssignaturen nicht austauschbar sind),
   - `agent_id` = eigene ID, `cluster_id` = konfigurierte Cluster-ID, `stream_id` = `TunnelOpen.stream_id`,
   - `issued_at - skew ≤ now ≤ expires_at + skew`, Laufzeit ≤ `tunnel.max_header_ttl_seconds`
     (Standard 60 s), `issued_at` nicht vor dem Start des Prozesses (der Nonce-Cache liegt im
     Arbeitsspeicher; Header von vor einem Neustart werden so nie angenommen),
   - Nonce 16 Byte, nicht bereits gesehen,
   - Impersonation: entweder `read_only_background` ohne Benutzer/Gruppen oder Benutzer
     `zenitdeck:user:<name>` und höchstens 16 Gruppen `zenitdeck:<…>` (nie `system:*`).
   Abgelehnt → `TunnelAck{accepted: false, reason}` auf dem Steuer-Stream.
3. Angenommen → der Agent öffnet `Tunnel`, erster Frame `TunnelHello`. Danach trägt der Stream genau
   **einen** HTTP/1.1-Request (Panel → Agent) und dessen Antwort (Agent → Panel) als rohe Bytes in
   `TunnelData`-Frames (≤ 32 KiB). Nach `101 Switching Protocols` (SPDY oder WebSocket: exec,
   attach, port-forward) trägt derselbe Stream die Upgrade-Verbindung. `TunnelHalfClose` beendet eine
   Richtung, `TunnelClose{error}` den Tunnel. `proto/tunnel.Conn` bildet das auf ein `net.Conn` ab
   und kann vom Panel für den client-go-Transport wiederverwendet werden.
4. Reverse-Proxy (`cluster-agent/internal/kubeproxy`):
   - entfernt `Authorization`, `Proxy-Authorization`, alle `Impersonate-*`- und `X-Remote-*`-Header,
   - setzt den eigenen ServiceAccount-Token (projiziert, wird alle `kubernetes.token_reload_seconds`
     neu gelesen) und `Impersonate-User`/`Impersonate-Group` aus dem signierten Header,
   - **Hintergrundzugriff** (`read_only_background`): keine Impersonation, nur Lesezugriffe,
   - **Modus `readonly`**: alle Nicht-Lesezugriffe werden abgelehnt, auch für impersonierte Benutzer,
   - Lesezugriff = `GET`/`HEAD` ohne Protokoll-Upgrade, ohne kodierte Pfadzeichen und ohne die
     Subressourcen `exec`, `attach`, `portforward`, `proxy` (Logs und Watches sind erlaubt),
   - Ablehnungen kommen als Kubernetes-`Status` (403), damit client-go sie sauber meldet,
   - TLS zu `https://kubernetes.default.svc` mit der In-Cluster-CA, nur HTTP/1.1 (für Upgrades),
     Antworten werden sofort geflusht (Watch, Logs).

## 3. Konfiguration (`config.json` im Secret)

Unbekannte Felder werden abgelehnt.

| Feld | Standard | Bedeutung |
|---|---|---|
| `panel_url` | – (Pflicht) | `https://…` des Panels (Registrierung) |
| `agent_endpoint` | aus der Registrierung | `host:port` des Agent-Gateways (optional) |
| `ca_fingerprint` | – (Pflicht) | `sha256:<64 hex>` der ZenitDeck-CA |
| `enroll_token` | – | Einmal-Token; wird nach der Registrierung entfernt |
| `cluster_id` | – (Pflicht) | UUID des Clusters in ZenitDeck |
| `mode` | `readonly` | `full` oder `readonly` |
| `secret.namespace` / `secret.name` | `zenitdeck-system` / `zenitdeck-cluster-agent` | eigenes Secret |
| `kubernetes.api_server_url` | `https://kubernetes.default.svc` | |
| `kubernetes.ca_file` / `token_file` | ServiceAccount-Mount | |
| `kubernetes.token_reload_seconds` | 60 | 1–3600 |
| `tunnel.max_header_ttl_seconds` | 60 | 1–300 |
| `tunnel.clock_skew_seconds` | 30 | 0–300 |
| `tunnel.max_concurrent` | 256 | gleichzeitige Tunnel |
| `tunnel.nonce_cache_max` | 100000 | |
| `tunnel.frame_bytes` | 32768 | 1 KiB–1 MiB |
| `tunnel.request_header_timeout_seconds` | 30 | |
| `clock.max_correction_seconds` | 600 | Begrenzung der Uhrkorrektur aus `Welcome` (0 = nie) |
| `heartbeat_interval_seconds` | 15 | bis `Welcome` einen Wert liefert |
| `health_interval_seconds` | 30 | |
| `log.level` / `log.format` | `info` / `json` | |

Beispiel (vom Panel erzeugt):

```json
{
  "panel_url": "https://deck.example.org",
  "ca_fingerprint": "sha256:…",
  "enroll_token": "zdt_…",
  "cluster_id": "0190a1b2-…",
  "mode": "full"
}
```

Schlüssel im Secret nach der Registrierung: `config.json`, `agent.key` (PKCS#8, Ed25519), `agent.crt`,
`ca.pem`, `identity.json`.

## 4. Anforderungen an das Import-YAML

**Namespace** `zenitdeck-system`, **ServiceAccount** `zenitdeck-cluster-agent`
(`automountServiceAccountToken: true`, der projizierte Token wird vom kubelet rotiert).

**Secret** `zenitdeck-cluster-agent` (Typ `Opaque`) mit nur `config.json`. Ein erneutes `kubectl apply`
überschreibt nur `config.json`; die vom Agent ergänzten Schlüssel bleiben erhalten.

**RBAC**

- Role in `zenitdeck-system`: `secrets` `get`, `update` mit `resourceNames: [zenitdeck-cluster-agent]`
  (kein `list`/`watch`/`create`; der Agent ruft nur genau diese beiden Verben für dieses Secret auf).
- ClusterRole `zenitdeck-cluster-agent-read`: `get`, `list`, `watch` auf alle Ressourcen aller API-Gruppen
  **außer** `secrets` (Kubernetes-RBAC kennt keine Ausnahmen: die Regeln müssen die Ressourcen
  aufzählen, bzw. das Panel generiert die Liste aus der Discovery des Clusters; Nodes müssen
  enthalten sein, der Health-Check listet sie), außerdem `nonResourceURLs: ["/version", "/healthz",
  "/readyz", "/api", "/api/*", "/apis", "/apis/*", "/openapi/*"]` `get`.
- `selfsubjectaccessreviews` (`authorization.k8s.io`) `create`.
- Impersonation: `groups` `impersonate` mit `resourceNames` = exakte Gruppennamen
  (`zenitdeck:role:admin`, `zenitdeck:role:operator`, `zenitdeck:role:readonly`, ggf. weitere).
  **Offener Punkt für den Import-Builder:** RBAC-`resourceNames` erlauben keine Platzhalter
  (`zenitdeck:*` aus SECURITY.md 4.4 ist so nicht umsetzbar). Für `users` gibt es zwei Varianten:
  (a) `impersonate` auf `users` ohne `resourceNames` – der Agent erlaubt nur `zenitdeck:user:*`
  (Prüfung im Agent), ein kompromittierter Pod mit dem SA-Token könnte aber jeden Benutzer
  impersonieren; im Modus `full` ändert das nichts (SA ist ohnehin cluster-admin-äquivalent), im
  Modus `readonly` hebt es die Lesebeschränkung bei Kompromittierung auf. (b) `resourceNames` mit
  den exakten `zenitdeck:user:<name>` aller ZenitDeck-Benutzer, vom Panel bei Benutzeränderungen
  nachgeführt (im Modus `readonly` nur durch erneutes Anwenden des Import-YAML möglich).
  Empfehlung: `full` → (a), `readonly` → (b).
- Nur Modus `full`: ClusterRole `zenitdeck-cluster-agent-full` mit `bind`, `escalate` auf
  `clusterroles`/`roles` und `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` auf
  `clusterrolebindings`/`rolebindings` (Bindings mit Label `zenitdeck.io/managed=true`, ARCHITECTURE.md 5.4).

**Deployment** `zenitdeck-cluster-agent`, 1 Replica, `strategy: Recreate` (nie zwei Agents mit
derselben Identität gleichzeitig):

```yaml
spec:
  serviceAccountName: zenitdeck-cluster-agent
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    seccompProfile: { type: RuntimeDefault }
  containers:
    - name: agent
      image: <registry>/zenitdeck-cluster-agent@sha256:<digest>   # per Digest gepinnt
      args: ["run", "--config", "/etc/zenitdeck-cluster-agent/config.json"]
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: { drop: ["ALL"] }
      resources:
        requests: { cpu: 50m, memory: 64Mi }
        limits: { memory: 256Mi }
      volumeMounts:
        - { name: config, mountPath: /etc/zenitdeck-cluster-agent, readOnly: true }
  volumes:
    - name: config
      secret:
        secretName: zenitdeck-cluster-agent
        items: [{ key: config.json, path: config.json }]   # Schlüssel/Zertifikat NICHT mounten
        defaultMode: 0400
```

Der Agent öffnet keinen Port (keine Probes über HTTP; Neustart bei Fehlern über den Exit-Code).

**NetworkPolicy**: `policyTypes: [Ingress, Egress]`, kein Ingress; Egress nur zum Panel
(`panel_url` und Agent-Gateway, TCP) und zum API-Server (Service-IP von `kubernetes.default` bzw.
Endpoint-IPs der Control-Plane, TCP 443/6443) sowie DNS (UDP/TCP 53 zu kube-dns).

## 5. Image

`deploy/docker/cluster-agent.Dockerfile` (distroless `static-debian12:nonroot`, statisches Binary,
Benutzer 65532, schreibt nichts ins Dateisystem):

```bash
docker build -f deploy/docker/cluster-agent.Dockerfile --build-arg VERSION=v0.1.0 -t zenitdeck-cluster-agent .
```

## 6. Sicherheitsnotizen

- Benutzer-kubeconfig-Tokens (`zdk_…`) erreichen den Agent nie; er sieht nur die signierten
  Impersonation-Angaben (SECURITY.md 5.3).
- Wer nur den TLS-Kanal zum Agent kontrolliert, kann ohne Signaturschlüssel keinen Tunnel öffnen
  und keinen Header wiederverwenden (Nonce, Stream-Bindung, Zeitfenster, Startzeit-Untergrenze).
- Die Uhrkorrektur aus `Welcome.panel_time` (nicht signiert) wird nur bis
  `clock.max_correction_seconds` angewendet. Bei größerer Abweichung prüft der Agent gegen die lokale
  Uhr. Kurz nach einem Agent-Start können Header abgelehnt werden, wenn die Panel-Uhr nachgeht
  (`issued before agent start`); das Panel sollte Tunnel-Öffnungen in diesem Fall einmal mit neuem
  Header wiederholen.
