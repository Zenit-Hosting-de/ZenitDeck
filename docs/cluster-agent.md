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
     und **keine core/v1-Secrets** (einzelnes Secret, Liste, Watch, auch über den alten
     `/api/v1/watch/…`-Pfad): 403, Warnung im Log mit `requested_by`. Der ServiceAccount darf sein
     eigenes Secret (Privatschlüssel, Zertifikat) lesen; ohne diese Sperre könnte ein Hintergrund-
     Request es aus dem Cluster tragen. Pfade, die sich nicht eindeutig einordnen lassen (siehe
     unten), gelten dabei als Secret-Zugriff (fail closed),
   - **Modus `readonly`**: alle Nicht-Lesezugriffe werden abgelehnt, auch für impersonierte Benutzer,
   - Lesezugriff = `GET`/`HEAD` ohne Protokoll-Upgrade, ohne die Subressourcen `exec`, `attach`,
     `portforward`, `proxy` (auch nicht in der Form `/api/v1/proxy/…`; Logs und Watches sind
     erlaubt) und nur mit einem kanonischen Pfad: absolut, keine kodierten Zeichen (`RawPath`),
     keine leeren (`//`), `.`- oder `..`-Segmente und keine Backslashes. Sonst könnte der API-Server
     (oder eine Komponente davor) einen anderen Pfad auflösen als den geprüften,
   - Request-Body höchstens 16 MiB (`DefaultMaxRequestBodyBytes`, deutlich über dem eigenen Limit
     des API-Servers von 3 MiB): größere `Content-Length` sofort, Bodies ohne Länge beim Lesen →
     413 `RequestEntityTooLarge`. Upgrade-Streams (exec, attach, port-forward) sind kein Body und
     nicht betroffen,
   - Ablehnungen kommen als Kubernetes-`Status` (403 bzw. 413), damit client-go sie sauber meldet,
   - Logs enthalten nur Methode und Pfad, nie die Query: bei Pod-Exec stehen dort die Befehlszeile
     (`command=…`) und ggf. Argumente mit Geheimnissen. Fehler zum API-Server werden ohne die
     vollständige Upstream-URL protokolliert (nur die Ursache aus `*url.Error`),
   - TLS zu `https://kubernetes.default.svc` mit der In-Cluster-CA, nur HTTP/1.1 (für Upgrades),
     Antworten werden sofort geflusht (Watch, Logs).
5. Lebensdauer (Panel: `panel/internal/k8s/tunnel`, Agent: `cluster-agent/internal/conn`):
   - Ein offener Tunnel gehört nicht zum Steuer-Stream, über den er geöffnet wurde, sondern zur
     **Sitzung der Agent-Identität** (Agent-ID, an ihren Cluster gebunden). Ein Reconnect des
     Steuer-Streams desselben Agents – auch der sofortige Reconnect nach einer
     Zertifikatserneuerung – lässt laufende Watches, Exec- und Port-Forward-Tunnel weiterlaufen; das
     Tunnel-Limit (`max_tunnels_per_cluster`) zählt über Reconnects hinweg.
   - Ein `Tunnel`-Stream wird nur angenommen, wenn er mit dem Zertifikat des aktuellen Steuer-Streams
     des Agents authentifiziert ist oder mit dem des **vorherigen** Steuer-Streams (Erneuerung: der
     Agent kann einen kurz vor dem Reconnect empfangenen `TunnelOpen` noch über die alte Verbindung
     öffnen). Das vorherige Zertifikat wird dann wie beim Steuer-Stream gegen `agent_certs` und
     `cluster_agents` geprüft (nicht widerrufen, nicht abgelaufen, Agent nicht ausgemustert); da das
     Panel ältere Zertifikate beim ersten Connect mit dem neuen widerruft
     (`RetirePredecessors`), ist dieses Fenster kurz. Andere Zertifikate → `FailedPrecondition`.
   - Endet der Steuer-Stream ohne Nachfolger, schlagen noch ausstehende Öffnungen sofort fehl, neue
     Tunnel werden nicht geöffnet (`ErrNotConnected`), die offenen laufen höchstens
     `ReconnectGrace` weiter (Standard `missed_heartbeats × heartbeat_interval`, höchstens
     10 min). Kommt bis dahin kein Steuer-Stream desselben Agents zurück, werden alle Tunnel
     geschlossen und die Sitzung verworfen. Ein Tunnel endet außerdem, wenn das Zertifikat abläuft,
     mit dem sein Stream authentifiziert wurde.
   - **Sofort** geschlossen werden alle Tunnel (auch die über einen Reconnect geretteten), wenn das
     Panel den Cluster trennt (`Gateway.Disconnect`: Cluster gelöscht oder neu importiert,
     Zertifikate widerrufen), wenn sich ein anderer Agent für denselben Cluster verbindet (der alte ist
     ausgemustert) und beim Herunterfahren des Panels.
   - Beim Herunterfahren lässt der Agent offene Tunnel bis `tunnel.shutdown_grace_seconds`
     auslaufen, hält dabei den Steuer-Stream offen und schließt ihn zuletzt.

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

Erzeugt von `panel/internal/k8s/importer` (Golden-Files unter `testdata/`); Grundsatz: nur die Verben,
die der Agent bzw. das Panel über den Tunnel als ServiceAccount tatsächlich benutzt.

- Role `zenitdeck-cluster-agent-secret` in `zenitdeck-system`: `secrets` `get`, `update` mit
  `resourceNames: [zenitdeck-cluster-agent]` (kein `patch`/`list`/`watch`/`create`/`delete`;
  `cluster-agent/internal/state` liest das Secret und schreibt es mit einem vollständigen `Update`
  samt `resourceVersion` zurück, Konflikte werden mit neuem Lesen wiederholt).
- ClusterRole `zenitdeck-cluster-agent-readonly`: `get`, `list`, `watch` auf alle Ressourcen aller
  API-Gruppen **außer** `secrets` (Kubernetes-RBAC kennt keine Ausnahmen: die Core-Ressourcen werden
  aufgezählt, dazu die eingebauten API-Gruppen ohne Secrets und
  `kubernetes.readonly_extra_api_groups`; Nodes sind enthalten, der Health-Check listet sie),
  außerdem `nonResourceURLs` (`/api`, `/api/*`, `/apis`, `/apis/*`, `/healthz`, `/livez`, `/readyz`,
  `/openapi`, `/openapi/*`, `/version`) `get`.
- Kein `create` auf `selfsubjectaccessreviews`/`selfsubjectrulesreviews` für den ServiceAccount: die
  Berechtigungsprüfungen des Panels laufen impersoniert als Benutzer (Kubernetes autorisiert sie mit
  dessen Identität; `system:basic-user` erlaubt sie allen authentifizierten Benutzern), und als
  ServiceAccount (Hintergrundzugriff) sendet der Agent nie einen `POST`.
- ClusterRole `zenitdeck-cluster-agent-impersonate`: `groups` `impersonate` mit `resourceNames` =
  exakte Gruppennamen (`zenitdeck:role:admin`, `zenitdeck:role:operator`, `zenitdeck:role:readonly`,
  im Modus `full` zusätzlich `zenitdeck:rbac-manager`) und `users` `impersonate`. Keine
  Impersonation von `serviceaccounts`, `uids` oder `userextras` (der Agent setzt nie
  `Impersonate-Uid`/`Impersonate-Extra-*` und entfernt sie aus eingehenden Requests).
  **Sicherheitshinweis für `readonly` (SECURITY.md 4.4, 5.3):** Kubernetes-RBAC erlaubt keine
  Platzhalter in `resourceNames` (ein Muster wie `zenitdeck:user:*` ist nicht möglich). Für `users`
  gibt es daher zwei Varianten:
  (a) `impersonate` auf `users` ohne `resourceNames` – der Agent selbst lässt nur
  `zenitdeck:user:*` aus signierten Headern zu und lehnt Schreibzugriffe im Modus `readonly` ab.
  Ein **kompromittierter `readonly`-Pod** mit Zugriff auf das ServiceAccount-Token umgeht den
  Agent jedoch und darf gegen den kube-apiserver **jeden beliebigen Benutzer** impersonieren –
  einschließlich eines an `cluster-admin` gebundenen Benutzers (`groups` bleibt zwar auf
  `zenitdeck:role:*` beschränkt, `serviceaccounts`/`uids`/`userextras` bleiben gesperrt). Im Modus
  `full` ändert das nichts (der SA ist über `zenitdeck:rbac-manager` ohnehin cluster-admin-äquivalent);
  im Modus `readonly` hebt es die Lesebeschränkung bei Pod-Kompromittierung jedoch auf.
  (b) **Empfehlung für striktes `readonly`:** `resourceNames` auf `users` mit den exakten
  `zenitdeck:user:<name>`-Namen aller ZenitDeck-Benutzer einschränken (muss bei Benutzeränderungen
  durch erneutes Anwenden des Import-YAML nachgeführt werden).
  Der Import-Builder (`panel/internal/k8s/importer`) erzeugt derzeit Variante (a) in beiden Modi;
  wer ein `readonly`-Cluster gegen eine Kompromittierung des Cluster-Agent-Pods absichern will,
  sollte die erzeugte ClusterRole vor dem Anwenden gemäß (b) auf explizite `resourceNames` begrenzen.
- Nur Modus `full`: ClusterRole `zenitdeck-rbac-manager`, gebunden **nicht** an den ServiceAccount,
  sondern an die Gruppe `zenitdeck:rbac-manager`, die nur der Agent auf eine signierte Panel-Anfrage
  hin impersonieren darf (Schreibvorgänge erscheinen so als handelnder Benutzer im Audit-Log):
  `bind`, `escalate` (und `get`, `list`, `watch`) auf `clusterroles`/`roles`, `create` auf
  `clusterroles`, `update`, `patch`, `delete` nur auf `zenitdeck-operator`/`zenitdeck-operator-nodes`,
  und `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` auf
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
- Im Modus `readonly` schützt die Einschränkung vor einem kompromittierten **Panel**, nicht aber
  automatisch vor einem kompromittierten **Cluster-Agent-Pod**: Solange `users` `impersonate` ohne
  `resourceNames` gewährt wird (Abschnitt 4, Variante a), kann ein Angreifer mit dem SA-Token
  direkt gegen den API-Server jeden Benutzer (einschließlich `cluster-admin`-gebundener Benutzer)
  impersonieren (SECURITY.md 5.3). Für strikte Trennung `resourceNames` auf explizite
  `zenitdeck:user:<name>`-Einträge begrenzen.
