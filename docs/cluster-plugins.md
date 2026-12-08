# Cluster type plugins (Phase 3)

Five cluster types on the shared `clustertypes.Provider` interface, with an
API for their status and their few direct operations, and status views for
the logical cluster detail page.

| Type (`logical_clusters.type`) | Package | Roles | Create | Join | Remove |
| --- | --- | --- | --- | --- | --- |
| `proxmox` | `panel/internal/clustertypes/proxmox` | – (all members are PVE nodes) | `pvecm create` + `pvecm add` | `pvecm add` (needs a quorate cluster) | `pvecm delnode` (destructive, quorum aware) |
| `ceph` | `panel/internal/clustertypes/ceph` | `mon`, `mgr`, `osd`, `mds`, `admin` | adoption (fsid check) | adoption | OSD out → safe-to-destroy → purge (destructive) |
| `ha-keepalived` | `panel/internal/clustertypes/hakeepalived` | `vrrp` | render + write config, enable, restart | render on the new member (re-render on unicast) | stop + disable (destructive) |
| `ha-patroni` | `panel/internal/clustertypes/hapatroni` | – | adoption (scope check) | adoption | membership only |
| `ha-redis-sentinel` | `panel/internal/clustertypes/haredis` | `sentinel` (default), `redis` | adoption | adoption | membership only |

Shared code is in `panel/internal/clustertypes/clustertools`. It holds the
JSON configuration, strict validation of every agent action, the plan
builder and renderer, and the member/report helpers. It also holds
`Executor`, which runs a plan's agent, poll, wait and membership steps.
`panel/internal/clustertypes/plugins` creates all five providers and
registers them.

## Agent contract

The providers only use the `ClusterToolAction` of the agent protocol
(`proto/zenitdeck/agent/v1/clustertools.proto`, oneof field 110) and
`ServiceAction.Control` for keepalived unit control. `clustertools.GatewayAgent`
refuses every other envelope.

Each provider validates every action again before sending it
(`clustertools.ValidateAction`): names, IPs, router IDs, REST URLs,
fingerprints and OSD IDs. Plans never contain secrets. The Proxmox password
join carries the runtime marker `pve_root_password`, which the executor
fills through its `RuntimeFiller` when it runs the step.

| Provider | Status ops | Change ops |
| --- | --- | --- |
| proxmox | `PveStatus` | `PveCreate`, `PveJoin`, `PveDelNode` |
| ceph | `CephStatus`, `CephOsdList`, `CephOsdSafeToDestroy` | `CephOsdOut`, `CephOsdIn`, `CephOsdPurge` |
| ha-keepalived | `KeepalivedStatus` | `KeepalivedRender`, unit ENABLE/RESTART/STOP/DISABLE |
| ha-patroni | `PatroniStatus` | `PatroniSwitchover`, `PatroniFailover` |
| ha-redis-sentinel | `RedisSentinelStatus` | `RedisSentinelFailover` |

## Configuration

JSON section `cluster_plugins` (`clustertools.Config`, defaults in
`clustertools.DefaultConfig()`, strict parsing with `clustertools.ParseConfig`):

```json
{
  "cluster_plugins": {
    "status_timeout": "15s",
    "action_timeout": "2m",
    "concurrency": 8,
    "max_members": 64,
    "proxmox": { "create_timeout": "5m", "join_timeout": "10m", "delnode_timeout": "5m", "settle_wait": "30s" },
    "ceph": { "safe_to_destroy_timeout": "12h", "safe_to_destroy_poll": "30s", "purge_timeout": "5m", "max_osd_id": 9999 },
    "keepalived": { "unit": "keepalived.service", "render_timeout": "2m", "max_instances": 16 },
    "patroni": { "max_lag_bytes": 16777216 },
    "redis": { "min_sentinels": 3 }
  }
}
```

The per-cluster configuration (`logical_clusters.config`) is checked
against the JSON schema embedded in each provider (`<type>/schemas/<type>.json`)
and decoded strictly.

## API: `zenitdeck.api.v1.ClusterPluginService`

Defined in `proto/zenitdeck/api/v1/clusterplugins.proto`. Implemented by
`panel/internal/clusterpluginsapi`. Every change is audited with its
result; `TargetKind` is `logical_cluster`.

| RPC | Min. role | Extra checks | Audit action |
| --- | --- | --- | --- |
| `GetPluginStatus` | readonly | – | – |
| `CephOsdAction` OUT / IN | operator | – | `cluster.ceph.osd_out` / `cluster.ceph.osd_in` |
| `CephOsdAction` PURGE | operator (policy), **admin** (handler) | `confirm_name = "osd.<id>"`, fresh second factor (`auth.fresh_mfa_window`), OSD out and safe-to-destroy | `cluster.ceph.osd_purge` |
| `PatroniSwitchover` | operator | `confirm_name` = cluster name, candidate must be a running replica | `cluster.patroni.switchover` / `cluster.patroni.failover` |
| `RedisFailover` | operator | `confirm_name` = cluster name, valid master name | `cluster.redis.failover` |
| `PlanMembers` (JOIN / REMOVE) | operator | none; nothing is executed | – |
| `ExecutePlan` | operator; destructive plans (e.g. Proxmox VE node removal) **admin** (handler) | destructive: `confirm_name` = cluster name and a fresh second factor; `pve_root_password` required when a step needs it | `cluster.plugin.plan_execute` |

`ExecutePlan` plans again on the panel, checks the access the result needs and queues the job `clusterplugins.plan` (follow it with `UpdateService.WatchJob`). The job plans once more with the then current state (a plan that became destructive is refused), runs the agent steps in their batches with `clustertools.Executor` and then adds or removes the `logical_cluster_members` rows. `pve_root_password` is kept only in panel memory, keyed by the job, until the job used it or `cluster_plugins.plan_secret_ttl` (default 1h) passed; it is never stored in the job payload, logged or audited. After a panel restart such a job fails and has to be executed again.

## Wiring (integrator)

All steps are wired in `panel/internal/server/features_phase3.go`.

1. **Config** (`panel/internal/config/config.go`):
   - add `ClusterPlugins clustertools.Config `json:"cluster_plugins"`` to `Config`;
   - add `ClusterPlugins: clustertools.DefaultConfig(),` in `Default()`;
   - add `c.ClusterPlugins.Validate(),` to the validation list (next to `c.Clusters.Validate()`).
2. **Providers** (`panel/internal/server/server.go`, after `clusterTypes := clustertypes.DefaultRegistry()`):

   ```go
   pluginAgent := clustertools.NewGatewayAgent(a.Gateway)
   pluginProviders, err := plugins.New(cfg.ClusterPlugins, pluginAgent)
   if err != nil {
       return fmt.Errorf("cluster plugins: %w", err)
   }
   if err := pluginProviders.Register(clusterTypes); err != nil {
       return fmt.Errorf("cluster plugins: %w", err)
   }
   ```

   `clusterTypes` is the registry that is already passed to `clusterapi.Deps.Types`.
3. **Handler**:

   ```go
   a.ClusterPlugins, err = clusterpluginsapi.New(clusterpluginsapi.Deps{
       Clusters:       clusterpluginsapi.DBLoader{Q: d.Q, Agents: a.Gateway},
       Plugins:        pluginProviders,
       Audit:          d.Audit,
       Log:            d.Log.With("component", "api"),
       FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,
       Plans: &clusterpluginsapi.PlanDeps{
           Planner:   pluginProviders,
           Members:   clusterpluginsapi.DBMembers{Q: d.Q, Agents: a.Gateway},
           Jobs:      a.Jobs,
           JobsDB:    d.Pool,
           Agent:     pluginAgent,
           SecretTTL: cfg.ClusterPlugins.PlanSecretTTL.Duration,
       },
   })
   // ...
   err = a.ClusterPlugins.RegisterJobs(a.Jobs) // job kind clusterplugins.plan
   ```

   With `Plans` nil, `PlanMembers` and `ExecutePlan` answer `Unimplemented`
   and `RegisterJobs` fails; the panel always sets it, so both RPCs are
   available in every installation.

   Add the field `ClusterPlugins *clusterpluginsapi.Service`. Then register it on the mux:
   `path, h = apiv1connect.NewClusterPluginServiceHandler(a.ClusterPlugins, interceptors); mux.Handle(path, limit(h))`.
4. **Auth policy** (`panel/internal/api/policy.go`): `maps.Copy(m, clusterpluginsapi.Policy())`.
5. **Plan execution** (done): `plugins.Providers.BuildMembers` returns the neutral join/remove plan; `clusterpluginsapi` (`plans.go`) runs it in the job `clusterplugins.plan` with `clustertools.Executor`, `InternalOps` that upsert or delete the membership rows (`DBMembers`) and a `RuntimeFiller` for `pve_root_password`. Wiring: `Deps.Plans` and `RegisterJobs(a.Jobs)`. Creating a new plugin cluster (`PlanCreate`) still only adopts the database rows.

   Tests: `clusterpluginsapi/plans_test.go` (Proxmox VE join/remove end to end on a fake agent, refusals, secrets), `plans_db_test.go` (`DBMembers`, `PlanMembers` refusals) and the real-agent e2e test (`panel/internal/server/e2e_phase3_test.go`, `checkPluginPlans`), which checks against the wired panel that both RPCs are enabled, operator-only, resolve servers from the database and refuse generic clusters. The frontend is described under "Frontend" below.

### Frontend

The feature is `panel-frontend/src/app/features/cluster-plugins/`, with its
public API in `index.ts`. Its texts are `TEXTE.clusterPlugins`
(`src/app/i18n/texte.ts`).

The logical cluster detail page (`features/clusters/cluster-detail.html`)
shows a "Plugin-Status" tab for the plugin cluster types
(`isPluginClusterType`). `app-cluster-plugin-status` loads `GetPluginStatus`
itself and refreshes every `refreshMs` (`cluster-plugins-settings.json`). It
shows the common state, reasons and member health, then the view for the
cluster type. The type views are also exported on their own and take a
`[status]` (`PluginStatus`) plus a `(changed)` output:
`app-pve-plugin-status`, `app-ceph-plugin-status`,
`app-keepalived-plugin-status`, `app-patroni-plugin-status`,
`app-redis-plugin-status`.

Dangerous operations (OSD purge, Patroni switchover/failover, Redis
failover) run through the shared step-up dialog (`shared/step-up`), which
asks for a fresh TOTP code when the panel requires one. The e2e tests are in
`e2e/cluster-plugins.spec.ts`.

Membership plans: operators see "Server aufnehmen" and "Mitglieder entfernen"
in the head of the plugin status. Both open `app-member-plan-dialog`
(`member-plan-dialog.ts`, view model `plan-model.ts`). It first asks for the
servers (for a join all servers that are not yet members, plus optional
roles; for a removal the current members), then calls `PlanMembers` and shows
the plan: summary, operation, the "Destruktiv" flag, the plugin's warnings,
the steps per batch (kind, server, role, "Passwort nötig") and the agent
actions as JSON in a fold-out block. "Plan ausführen" sends `ExecutePlan` with
exactly the planned members through the step-up flow. A destructive plan
needs the typed cluster name and is disabled for non-admins (the panel checks
role, name and fresh second factor again). When a step needs it, the dialog
asks for the root@pam password of an existing Proxmox VE node (the join
peer); it is sent only with `ExecutePlan` and cleared once the job started,
on "Zurück" and when the dialog closes. Once started, the dialog shows the
job `clusterplugins.plan` with `app-job-progress` (`UpdateService.WatchJob`);
closing it (also by Escape or the backdrop, which are ignored while a call
runs) reloads the status. Texts are `TEXTE.clusterPlugins.plan`.
Unit tests: `plan-model.spec.ts`, `member-plan-dialog.spec.ts` and
`cluster-plugin-status.spec.ts`.

Only zenit-ui components are used, plus the existing placeholder
`app-ph-code-block` for the agent actions (see `docs/zenit-ui-requests.md`).
